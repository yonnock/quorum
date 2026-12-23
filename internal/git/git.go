// Package git wraps the git commands quorum needs.
//
// Everything runs against an explicit directory rather than relying on the
// process working directory: the review core and the fix pipeline both juggle
// the user's checkout and a detached worktree at the same time, and a command
// that lands in the wrong one is exactly the mistake that touches somebody's
// uncommitted work.
package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/yungweng/quorum/internal/cachefs"
	"github.com/yungweng/quorum/internal/firstline"
	"github.com/yungweng/quorum/internal/proc"
)

// G runs git from a resolved binary.
type G struct {
	Bin       string
	hooksPath string
	// backoff is the wait before a remote read is repeated, times the attempt.
	// Zero means remoteReadBackoff.
	backoff time.Duration
}

func New(bin string) G {
	if bin == "" {
		bin = "git"
	}
	return G{Bin: bin}
}

// WithHooksPath returns a copy whose git commands use hooksPath without
// changing repository configuration on disk.
func (g G) WithHooksPath(hooksPath string) G {
	g.hooksPath = hooksPath
	return g
}

func (g G) args(args []string) []string {
	if g.hooksPath == "" {
		return args
	}
	return append([]string{"-c", "core.hooksPath=" + g.hooksPath}, args...)
}

// start runs git in its own process group, so cancelling ctx reaches whatever
// git spawned as well: a pre-push hook running a test suite, a credential
// helper, a transport. A plain exec.CommandContext kills only git itself.
func (g G) start(ctx context.Context, dir string, stdout, stderr io.Writer, args ...string) error {
	return proc.Run(ctx, 0, proc.Spec{Name: g.Bin, Args: args, Dir: dir, Stdout: stdout, Stderr: stderr})
}

func (g G) run(ctx context.Context, dir string, args ...string) (string, error) {
	out, _, err := g.runStderr(ctx, dir, args...)
	return out, err
}

// runStderr is run that also returns everything a failed git wrote to stderr;
// the error itself only has room for the first line.
func (g G) runStderr(ctx context.Context, dir string, args ...string) (string, string, error) {
	args = g.args(args)
	var stdout, stderr bytes.Buffer
	if err := g.start(ctx, dir, &stdout, &stderr, args...); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", msg, fmt.Errorf("git %s: %s", strings.Join(args, " "), firstline.Trimmed(msg))
	}
	return strings.TrimSpace(stdout.String()), "", nil
}

// A remote read is asked remoteReadAttempts times before its failure counts,
// with remoteReadBackoff times the attempt in between: 12 seconds in all.
const (
	remoteReadAttempts = 4
	remoteReadBackoff  = 2 * time.Second
)

// networkSigns are matched against git's stderr. Like the GitHub client's
// list they are deliberately narrow: a missing repository or a refused
// credential must not look retryable.
var networkSigns = []string{
	"could not resolve host",
	"temporary failure in name resolution",
	"failed to connect to",
	"connection timed out",
	"operation timed out",
	"connection reset",
	"connection refused",
	"tls handshake",
	"ssl_error_syscall",
	"unexpected disconnect",
	"early eof",
	"the requested url returned error: 5",
}

func networkFailure(stderr string) bool {
	low := strings.ToLower(stderr)
	for _, sign := range networkSigns {
		if strings.Contains(low, sign) {
			return true
		}
	}
	return false
}

// runRemoteRead runs a command that only reads from the remote, and repeats it
// while the failure is the network's. A run that is an hour in asks the remote
// for a ref dozens of times; one name lookup that fails for a second must not
// end it. Never use this for a push: a hook may already have run, and a
// request that failed late may still have reached the remote.
func (g G) runRemoteRead(ctx context.Context, dir string, args ...string) (string, error) {
	backoff := g.backoff
	if backoff == 0 {
		backoff = remoteReadBackoff
	}
	for attempt := 1; ; attempt++ {
		out, stderr, err := g.runStderr(ctx, dir, args...)
		if err == nil || attempt == remoteReadAttempts || ctx.Err() != nil || !networkFailure(stderr) {
			return out, err
		}
		select {
		case <-time.After(time.Duration(attempt) * backoff):
		case <-ctx.Done():
			return "", err
		}
	}
}

// runCombined is for commands whose output matters even when they fail, such as
// a push whose pre-push hook printed the reason.
func (g G) runCombined(ctx context.Context, dir string, args ...string) (string, error) {
	args = g.args(args)
	var out bytes.Buffer
	err := g.start(ctx, dir, &out, &out, args...)
	return out.String(), err
}

func (g G) Toplevel(ctx context.Context, dir string) (string, error) {
	return g.run(ctx, dir, "rev-parse", "--show-toplevel")
}

func (g G) RevParse(ctx context.Context, dir, rev string) (string, error) {
	return g.run(ctx, dir, "rev-parse", rev)
}

// CurrentBranch returns the checked-out branch name, or "HEAD" when detached.
func (g G) CurrentBranch(ctx context.Context, dir string) (string, error) {
	return g.run(ctx, dir, "rev-parse", "--abbrev-ref", "HEAD")
}

func (g G) Fetch(ctx context.Context, dir, remote, refspec string) error {
	_, err := g.runRemoteRead(ctx, dir, "fetch", "-q", remote, refspec)
	return err
}

// FetchBranch updates origin's remote-tracking ref for branch, forcing it
// when the branch was rewritten.
// FetchAll refreshes every branch of origin and drops the ones deleted there.
func (g G) FetchAll(ctx context.Context, dir string) error {
	_, err := g.runRemoteRead(ctx, dir, "fetch", "--prune", "--quiet", "origin")
	return err
}

func (g G) FetchBranch(ctx context.Context, dir, branch string) error {
	return g.Fetch(ctx, dir, "origin", fmt.Sprintf("+refs/heads/%s:refs/remotes/origin/%s", branch, branch))
}

// ErrRefNotFound reports that the remote has no such ref.
var ErrRefNotFound = errors.New("ref not found on remote")

// refNotFoundError keeps the message naming the ref and remote while matching
// ErrRefNotFound.
type refNotFoundError struct{ ref, remote string }

func (e refNotFoundError) Error() string {
	return fmt.Sprintf("could not resolve %s on %s", e.ref, e.remote)
}

func (e refNotFoundError) Is(target error) bool { return target == ErrRefNotFound }

// LsRemote asks the remote what a ref currently points at, without fetching.
// This is how head drift is detected: the local worktree cannot answer it.
// A ref the remote does not have is reported as ErrRefNotFound.
func (g G) LsRemote(ctx context.Context, dir, remote, ref string) (string, error) {
	out, err := g.runRemoteRead(ctx, dir, "ls-remote", remote, ref)
	if err != nil {
		return "", err
	}
	sha, _, ok := strings.Cut(out, "\t")
	if !ok || sha == "" {
		return "", refNotFoundError{ref: ref, remote: remote}
	}
	return sha, nil
}

// TrackedFiles lists every path the index of dir tracks, relative to the
// repository root.
func (g G) TrackedFiles(ctx context.Context, dir string) ([]string, error) {
	out, err := g.run(ctx, dir, "ls-files", "-z", "--full-name")
	if err != nil {
		return nil, err
	}
	return strings.FieldsFunc(out, func(r rune) bool { return r == 0 }), nil
}

// ShowFile returns a tracked file's content at rev. ok is false when the path
// does not exist there; only a real read failure is an error.
func (g G) ShowFile(ctx context.Context, dir, rev, path string) (string, bool, error) {
	if _, err := g.run(ctx, dir, "rev-parse", "-q", "--verify", rev+"^{tree}"); err != nil {
		return "", false, err
	}
	entry, err := g.run(ctx, dir, "ls-tree", "--name-only", rev, "--", path)
	if err != nil {
		return "", false, err
	}
	if entry == "" {
		return "", false, nil
	}
	out, err := g.run(ctx, dir, "show", rev+":"+path)
	if err != nil {
		return "", false, err
	}
	return out, true, nil
}

func (g G) WorktreeAdd(ctx context.Context, repoRoot, path, sha string) error {
	_, err := g.run(ctx, repoRoot, "worktree", "add", "--quiet", "--detach", path, sha)
	return err
}

// WorktreeRemove drops a worktree. Git can fail on dependency managers' read-
// only directories, so cache-owned worktrees get a filesystem fallback. The
// regular repository sweeps prune a registration left by that fallback.
func (g G) WorktreeRemove(ctx context.Context, repoRoot, path string) {
	if _, err := g.run(ctx, repoRoot, "worktree", "remove", path, "--force"); err != nil {
		_ = cachefs.RemoveAll(path)
	}
}

func (g G) WorktreePrune(ctx context.Context, repoRoot string) {
	_, _ = g.run(ctx, repoRoot, "worktree", "prune")
}

func (g G) Dirty(ctx context.Context, dir string) (bool, error) {
	out, err := g.StatusPorcelain(ctx, dir)
	if err != nil {
		return false, err
	}
	return out != "", nil
}

func (g G) StatusPorcelain(ctx context.Context, dir string) (string, error) {
	return g.run(ctx, dir, "status", "--porcelain")
}

// StatusPorcelainTracked returns staged and unstaged changes to tracked files,
// excluding untracked paths. Callers use it when generated files may be safe
// to discard but changes to the checked-out source are not.
func (g G) StatusPorcelainTracked(ctx context.Context, dir string) (string, error) {
	return g.run(ctx, dir, "status", "--porcelain", "--untracked-files=no")
}

// CleanUntracked removes untracked files and directories while preserving
// ignored paths. It is deliberately narrower than reset: tracked changes are
// evidence of a bad run and must remain available for diagnosis.
func (g G) CleanUntracked(ctx context.Context, dir string) error {
	_, err := g.run(ctx, dir, "clean", "-fd")
	return err
}

// LogOneline lists the commits in a range, one per line, following only the
// first parent. A fix round that merged the base branch would otherwise list
// every commit the merge brought in - other PRs' work - as its own; with
// --first-parent that merge stays a single line.
func (g G) LogOneline(ctx context.Context, dir, revRange string) string {
	out, _ := g.run(ctx, dir, "log", "--oneline", "--first-parent", revRange)
	return out
}

// Push pushes a SHA that PrePush already verified to a branch on the remote.
//
// Pinning the source SHA closes the gap between verification and transport: a
// hook cannot move HEAD and make the command push code it did not verify. The
// hook already ran through PrePush, so the transport must not run it again.
func (g G) Push(ctx context.Context, dir, remote, branch, sha string) (string, error) {
	return g.runCombined(ctx, dir, "push", "-q", "--no-verify", remote, sha+":refs/heads/"+branch)
}

// PrePush runs the configured pre-push hook against HEAD.  A failed push by
// itself cannot tell a local hook failure from a remote rejection; this probe
// can.
//
// run executes the command in the environment the repository's checks run in. A
// hook that verifies an earlier check compares the settings of both, and one
// started without the project's toolchain can fail for that reason alone.
func (g G) PrePush(ctx context.Context, dir, remote, branch, sha, remoteSHA string, run HookRunner) (string, error) {
	input, err := os.CreateTemp("", "quorum-pre-push-*")
	if err != nil {
		return "", err
	}
	path := input.Name()
	defer os.Remove(path)
	if _, err := fmt.Fprintf(input, "HEAD %s refs/heads/%s %s\n", sha, branch, remoteSHA); err != nil {
		input.Close()
		return "", err
	}
	if err := input.Close(); err != nil {
		return "", err
	}
	url, err := g.run(ctx, dir, "remote", "get-url", "--push", remote)
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	err = run(ctx, &out, g.Bin, g.args([]string{"hook", "run", "--ignore-missing", "--to-stdin=" + filepath.Clean(path), "pre-push", "--", remote, url}))
	return out.String(), err
}

// HookRunner runs one git command and writes everything it prints to out.
type HookRunner func(ctx context.Context, out io.Writer, name string, args []string) error

func (g G) PrePushPath(ctx context.Context, dir string) (string, error) {
	return g.run(ctx, dir, "rev-parse", "--path-format=absolute", "--git-path", "hooks/pre-push")
}

// UnmergedFiles lists paths whose index entries are still unresolved after a
// merge stopped. An empty result distinguishes an ordinary merge failure from
// conflicts that the fix session can resolve.
func (g G) UnmergedFiles(ctx context.Context, dir string) (string, error) {
	return g.run(ctx, dir, "diff", "--name-only", "--diff-filter=U")
}

// MergeConflicts reports whether merging theirs into ours would conflict,
// without touching the worktree or the index.
//
// It reads the full merge instead of asking `git merge-tree --quiet`. The
// quiet mode stops at the first conflict and answers through its exit status
// alone, and git 2.54 exits 0 from it when the two sides also changed
// different files of a directory that sorts after the conflicting path: a
// conflicting merge then reads as clean. A real merge that conflicts exits 1
// after printing its tree; an exit 1 without one is a merge git could not
// start, such as an unknown revision.
func (g G) MergeConflicts(ctx context.Context, dir, ours, theirs string) (bool, error) {
	var stdout, stderr bytes.Buffer
	err := g.start(ctx, dir, &stdout, &stderr, "merge-tree", "--write-tree", "--name-only", ours, theirs)
	if err == nil {
		return false, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 && stdout.Len() > 0 {
		return true, nil
	}
	msg := strings.TrimSpace(stderr.String())
	if msg == "" {
		msg = err.Error()
	}
	return false, fmt.Errorf("git merge-tree: %s", firstline.Trimmed(msg))
}

// IsAncestor reports whether ancestor is reachable from descendant. It is how
// "the local branch is merely behind origin" is told apart from "the local
// branch carries commits of its own": a fix pipeline pushes to origin without
// ever moving the local ref, so falling behind is routine and loses nothing,
// while own commits would be silently overtaken.
func (g G) IsAncestor(ctx context.Context, dir, ancestor, descendant string) (bool, error) {
	err := g.start(ctx, dir, nil, nil, "merge-base", "--is-ancestor", ancestor, descendant)
	if err == nil {
		return true, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("git merge-base --is-ancestor: %v", err)
}

// MergeBase returns the best common ancestor of a and b.
func (g G) MergeBase(ctx context.Context, dir, a, b string) (string, error) {
	return g.run(ctx, dir, "merge-base", a, b)
}

func (g G) HasLocalBranch(ctx context.Context, dir, branch string) bool {
	_, err := g.run(ctx, dir, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	return err == nil
}

func (g G) ChangedFiles(ctx context.Context, dir, revRange string, pathspecs ...string) (string, error) {
	args := append([]string{"diff", "--name-only", revRange}, appendPathspecs(pathspecs)...)
	return g.run(ctx, dir, args...)
}

// ChangedFilesNoRenames reports both sides of a rename as delete and add.
func (g G) ChangedFilesNoRenames(ctx context.Context, dir, revRange string) (string, error) {
	return g.run(ctx, dir, "diff", "--no-renames", "--name-only", revRange)
}

func (g G) Diff(ctx context.Context, dir, rev string, pathspecs ...string) string {
	args := append([]string{"diff", rev}, appendPathspecs(pathspecs)...)
	out, _ := g.run(ctx, dir, args...)
	return out
}

func (g G) IsIgnored(ctx context.Context, dir, path string) bool {
	_, err := g.run(ctx, dir, "check-ignore", "-q", "--", path)
	return err == nil
}

func appendPathspecs(pathspecs []string) []string {
	if len(pathspecs) == 0 {
		return nil
	}
	return append([]string{"--"}, pathspecs...)
}
