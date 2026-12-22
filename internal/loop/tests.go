package loop

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/yungweng/quorum/internal/envexec"
	"github.com/yungweng/quorum/internal/git"
	"github.com/yungweng/quorum/internal/proc"
)

// testLogTailLines bounds how much test output goes into a fix prompt. The
// full log stays in the run directory.
const testLogTailLines = 80

// RepoTestCmdPath is the tracked file a repository can define its test gate
// in, so a team shares one gate instead of each machine configuring its own.
const RepoTestCmdPath = ".quorum/testcmd"

// RepoQuickCheckPath is the same for the command the fix session runs itself.
const RepoQuickCheckPath = ".quorum/quickcheck"

// exitOutdated is the exit code a test command answers with when every check
// passed but the base branch moved meanwhile, so that the result describes a
// comparison that is no longer current. It is EX_TEMPFAIL of sysexits.h.
const exitOutdated = 75

// maxOutdatedRuns bounds how often a gate that has to be current is repeated
// because the base moved during it.
const maxOutdatedRuns = 3

// resolveRepoCmd reads one of the repository's own commands from the base
// branch, never from the change under review: the gate runs unsandboxed on
// this machine, and reading it out of the diff would let the change under
// babysit weaken or hijack its own gate - the same reasoning as the .envrc
// stop. A command the change edits therefore only applies once it is merged.
func resolveRepoCmd(ctx context.Context, gitc git.G, repoRoot, base, path string) (string, error) {
	if err := gitc.FetchBranch(ctx, repoRoot, base); err != nil {
		return "", err
	}
	content, ok, err := gitc.ShowFile(ctx, repoRoot, "origin/"+base, path)
	if err != nil || !ok {
		return "", err
	}
	return strings.TrimSpace(content), nil
}

// ensureTestsGreen is the offline loop's counterpart of ensureCIGreen: it runs
// the configured test command in the worktree and repairs failures through the
// fix session, up to MaxCIFixes attempts per invocation. An empty TestCmd
// means the repository has no deterministic gate; the session prompts still
// demand that affected checks are run.
//
// Its result has to be current, because a push may follow: when the base moved
// during the command (exitOutdated), it runs again.
func (r *run) ensureTestsGreen() error { return r.testsGreen(false) }

// ensureRoundTestsGreen is the gate between two rounds. Nothing is pushed after
// it, and the gate before the push still has to pass on the current base, so
// checks that passed against the base of a few minutes ago are good enough.
func (r *run) ensureRoundTestsGreen() error { return r.testsGreen(true) }

func (r *run) testsGreen(acceptOutdated bool) error {
	if r.o.TestCmd == "" {
		return nil
	}
	outdated := 0
	for attempt := 0; ; {
		r.testRuns++
		logPath := filepath.Join(r.logDir, fmt.Sprintf("tests-%d.log", r.testRuns))
		r.enter(PhaseTests)
		r.rep.Step("Tests: " + r.o.TestCmd)
		release, err := r.takeTestSlot()
		if err != nil {
			return err
		}
		err = r.waitActivity("running local tests", func() error { return r.runTestCmd(logPath) })
		release()
		if cleanErr := r.requireCleanWorktree(fmt.Sprintf("tests-%d", r.testRuns)); cleanErr != nil {
			return cleanErr
		}
		if err == nil {
			r.rep.Info("tests green")
			return nil
		}
		if r.ctx.Err() != nil {
			return r.ctx.Err()
		}
		if proc.ExitCode(err) == exitOutdated {
			if acceptOutdated {
				r.rep.Info("tests green; the base moved meanwhile, and the gate before the push checks against it")
				return nil
			}
			if outdated++; outdated >= maxOutdatedRuns {
				return fmt.Errorf("%w: the base moved during each of %d runs of %s, see %s", ErrTestsRed, outdated, r.o.TestCmd, logPath)
			}
			r.rep.Info("tests green, but the base moved meanwhile; running them again")
			continue
		}
		reason := fmt.Sprintf("the test command failed with exit %d", proc.ExitCode(err))
		if errors.Is(err, proc.ErrTimeout) {
			reason = fmt.Sprintf("the test command timed out after %s (--fix-timeout; 0 disables)", r.o.FixTimeout)
		}

		attempt++
		if attempt > r.o.MaxCIFixes {
			r.rep.Notify("Tests rot", fmt.Sprintf("%s nach %d Fix-Versuchen weiter rot", r.targetLabel(), r.o.MaxCIFixes))
			return fmt.Errorf("%w (%d attempts): %s, see %s", ErrTestsRed, r.o.MaxCIFixes, r.o.TestCmd, logPath)
		}
		r.rep.Warn(fmt.Sprintf("%s; starting test fix %d/%d, see %s", reason, attempt, r.o.MaxCIFixes, logPath))

		preSHA, shaErr := r.p.Git.RevParse(r.ctx, r.worktree, "HEAD")
		if shaErr != nil {
			return shaErr
		}
		fixNumber := r.testFixTotal + 1
		r.enter(PhaseFix)
		step, err := r.fixStep(fmt.Sprintf("test-fix-%d", fixNumber), testFixPrompt(r.o.TestCmd, tailLines(logPath, testLogTailLines)))
		if err != nil {
			return err
		}
		r.testFixTotal = fixNumber
		label := fmt.Sprintf("Test fix %d", fixNumber)
		r.recordRound(label, preSHA)
		r.queueFixComment(step, label, preSHA)
	}
}

// runTestCmd executes TestCmd through the shell inside the worktree, through
// direnv when active, exactly like every other command the pipeline runs
// there. The log always gets everything; --verbose mirrors it to the terminal.
func (r *run) runTestCmd(logPath string) error {
	logFile, err := os.Create(logPath)
	if err != nil {
		return err
	}
	defer logFile.Close()
	var out io.Writer = logFile
	if r.o.Verbose && r.o.Out != nil {
		out = io.MultiWriter(logFile, r.o.Out)
	}
	return r.env.Run(r.ctx, r.o.FixTimeout, envexec.Cmd{
		Name:   "/bin/sh",
		Args:   []string{"-c", r.o.TestCmd},
		Stdout: out,
		Stderr: out,
	})
}

func tailLines(path string, n int) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Sprintf("(could not read %s: %v)", path, err)
	}
	lines := splitLines(string(data))
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.TrimRight(joinLines(lines), "\n")
}
