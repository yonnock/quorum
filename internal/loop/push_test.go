package loop

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yungweng/quorum/internal/deps"
	"github.com/yungweng/quorum/internal/envexec"
	"github.com/yungweng/quorum/internal/git"
	"github.com/yungweng/quorum/internal/target"
)

// A rejected push only reaches a fix session when the rejection is the
// repository's own verification. Every failure git describes in its own words
// - someone else pushed, credentials, a protected branch, the network - must
// end the run instead, because repairing those means touching the remote or
// other people's commits unattended.
func TestFixablePushRejectionOnlyCoversLocalVerification(t *testing.T) {
	unfixable := map[string]string{
		"someone else pushed": "! [rejected] feature -> feature (non-fast-forward)\nhint: Updates were rejected because the tip of your current branch is behind",
		"credentials":         "fatal: Authentication failed for 'https://example.invalid/acme/api.git/'",
		"no write access":     "remote: Permission to acme/api.git denied to example-user",
		"protected branch":    "remote: error: GH006: Protected branch update failed",
		"network":             "ssh: Could not resolve host: example.invalid",
		"nothing to read":     "   \n",
	}
	for name, out := range unfixable {
		if fixablePushRejection(&pushRejection{out: out}) {
			t.Errorf("%s must not be handed to a fix session: %q", name, out)
		}
	}

	hook := "pre-push hook\nsrc/app.ts(12,3): error TS2339: Property 'crumb' does not exist"
	if !fixablePushRejection(&pushRejection{out: hook, local: true}) {
		t.Error("a verification hook rejection must be repairable")
	}
	if fixablePushRejection(&pushRejection{out: hook}) {
		t.Error("unverified output must not be handed to a fix session")
	}
	lock := "Error: parallel golangci-lint is running"
	if fixablePushRejection(&pushRejection{out: lock, local: true}) {
		t.Error("a transient linter lock must not be handed to a fix session")
	}
}

func TestPrePushRetriesAGolangCILockAndThenPasses(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	bin := filepath.Join(dir, "git")
	script := `#!/bin/sh
set -eu
case "$1 $2" in
  "remote get-url") echo "example.invalid:acme/api.git" ;;
  "hook run")
    count=0
    if [ -f "` + calls + `" ]; then count=$(cat "` + calls + `"); fi
    count=$((count + 1))
    printf '%s' "$count" > "` + calls + `"
    if [ "$count" -eq 1 ]; then
      echo "Error: parallel golangci-lint is running"
      exit 1
    fi ;;
  *) echo "unexpected git call: $*" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	rep := &activityReporter{}
	r := &run{ctx: context.Background(), rep: rep, worktree: dir, branch: "feature/crumb-tray", timing: timings{prePushRetry: time.Nanosecond}}
	if out, err := r.prePushWithRetry(git.New(bin), "head-sha", "base-sha"); err != nil {
		t.Fatalf("retrying transient pre-push failure: %v\n%s", err, out)
	}
	wantActivities := []string{
		"running pre-push verification",
		"waiting to retry pre-push verification",
		"running pre-push verification",
	}
	if got := strings.Join(rep.started, "|"); got != strings.Join(wantActivities, "|") || rep.done != len(wantActivities) {
		t.Fatalf("push activities = %v, done %d; want %v, done %d",
			rep.started, rep.done, wantActivities, len(wantActivities))
	}
	data, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(data); got != "2" {
		t.Fatalf("pre-push attempts = %s, want 2", got)
	}
}

func TestPrePushBoundsAPersistentGolangCILock(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	bin := filepath.Join(dir, "git")
	script := `#!/bin/sh
set -eu
case "$1 $2" in
  "remote get-url") echo "example.invalid:acme/api.git" ;;
  "hook run")
    count=0
    if [ -f "` + calls + `" ]; then count=$(cat "` + calls + `"); fi
    printf '%s' "$((count + 1))" > "` + calls + `"
    echo "Error: parallel golangci-lint is running"
    exit 1 ;;
  *) echo "unexpected git call: $*" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &run{ctx: context.Background(), rep: nopReporter{}, worktree: dir, branch: "feature/crumb-tray", timing: timings{prePushRetry: time.Nanosecond}}
	out, err := r.prePushWithRetry(git.New(bin), "head-sha", "base-sha")
	if err == nil || !strings.Contains(err.Error(), "3 attempts") || !strings.Contains(out, "parallel golangci-lint") {
		t.Fatalf("persistent lock result = %q, %v", out, err)
	}
	data, readErr := os.ReadFile(calls)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if got := string(data); got != "3" {
		t.Fatalf("pre-push attempts = %s, want 3", got)
	}
}

func TestTouchesHookConfigCoversTheUsualHookFiles(t *testing.T) {
	for _, path := range []string{
		"lefthook.yml",
		"lefthook-local.yaml",
		"Makefile",
		".golangci.yml",
		".golangci.toml",
		"lefthook.toml",
		".pre-commit-config.yml",
		".pre-commit-config.yaml",
		RepoTestCmdPath,
		RepoQuickCheckPath,
		".husky/pre-push",
		"tools/.githooks/pre-push",
	} {
		if !touchesHookConfig(path) {
			t.Errorf("%s is hook configuration", path)
		}
	}
	for _, path := range []string{
		"frontend/package.json",
		"tools/Makefile",
		"frontend/src/app.ts",
		"backend/api/crumb_tray.go",
		"docs/reference.md",
	} {
		if touchesHookConfig(path) {
			t.Errorf("%s is not hook configuration", path)
		}
	}
}

func TestPushFixPromptForbidsBypassingTheVerification(t *testing.T) {
	got := pushFixPrompt("feature/crumb-tray", "error TS2339: Property 'crumb' does not exist", false)
	for _, want := range []string{
		"feature/crumb-tray",
		"error TS2339",
		"Do not push",
		"no --no-verify",
		"no changes to the hook configuration",
		"a line that is exactly:\n" + markerComment,
		"never mention AI",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("push fix prompt is missing %q", want)
		}
	}
}

// fakeFixer stands in for the fix session: it records the prompts it was given
// and writes the final message the pipeline reads back.
type fakeFixer struct {
	prompts []string
	onExec  func()
}

func (f *fakeFixer) Exec(_ context.Context, _ envexec.Env, _ time.Duration, prompt, outFile string, _ io.Writer) (string, error) {
	f.prompts = append(f.prompts, prompt)
	if f.onExec != nil {
		f.onExec()
	}
	return "fake-session", os.WriteFile(outFile, []byte("fixed the type error\n"), 0o644)
}

func (f *fakeFixer) Resume(_ context.Context, _ envexec.Env, _ time.Duration, _ string, prompt, outFile string, _ io.Writer) error {
	f.prompts = append(f.prompts, prompt)
	if f.onExec != nil {
		f.onExec()
	}
	return os.WriteFile(outFile, []byte("fixed the type error\n"), 0o644)
}

func noCommitPushFixRun(t *testing.T, remoteAfterFailure string) *run {
	t.Helper()
	dir := t.TempDir()
	queried := filepath.Join(dir, "queried")
	bin := filepath.Join(dir, "git")
	script := `#!/bin/sh
set -eu
case "$1 $2" in
  "rev-parse HEAD") echo "head-sha" ;;
  "rev-parse --path-format=absolute") echo "$PWD/.githooks/pre-push" ;;
  "remote get-url") echo "example.invalid:acme/api.git" ;;
  "hook run") echo "src/app.ts(12,3): error TS2339: Property 'crumb' does not exist"; exit 1 ;;
  "ls-remote origin")
    if [ -f "` + queried + `" ]; then
      printf '` + remoteAfterFailure + `\trefs/heads/feature/crumb-tray\n'
    else
      touch "` + queried + `"
      printf 'base-sha\trefs/heads/feature/crumb-tray\n'
    fi ;;
  "status --porcelain") ;;
  *) echo "unexpected git call: $*" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &run{
		p:        &Pipeline{Git: git.New(bin)},
		o:        Options{RepoRoot: dir},
		ctx:      context.Background(),
		rep:      nopReporter{},
		target:   target.Target{BranchOnly: true},
		branch:   "feature/crumb-tray",
		worktree: dir,
		logDir:   dir,
		msgDir:   dir,
		env:      envexec.Env{Worktree: dir},
		fixer:    &fakeFixer{},
	}
}

// pushFixRun builds a run whose fake git rejects the first push with hook
// output and accepts the second one, once the fake fix session has produced a
// commit. changed is what the fix commit touched.
func pushFixRun(t *testing.T, changed string, outOfBandPush bool) (*run, *fakeFixer) {
	t.Helper()
	dir := t.TempDir()
	flag := filepath.Join(dir, "fixed")
	pushed := filepath.Join(dir, "pushed")
	bin := filepath.Join(dir, "git")
	script := `#!/bin/sh
set -eu
if [ -f "` + flag + `" ]; then head=new-sha; else head=old-sha; fi
case "$1 $2" in
  "rev-parse HEAD") echo "$head" ;;
  "rev-parse --path-format=absolute") echo "$PWD/.githooks/pre-push" ;;
  "push -q")
    if [ "$head" = "new-sha" ]; then touch "` + pushed + `"; exit 0; fi
    echo "pre-push hook"
    echo "src/app.ts(12,3): error TS2339: Property 'crumb' does not exist"
    echo "error: failed to push some refs to 'example.invalid:acme/api.git'"
    exit 1 ;;
  "remote get-url") echo "example.invalid:acme/api.git" ;;
  "hook run")
	input=""
	for arg in "$@"; do case "$arg" in --to-stdin=*) input="${arg#--to-stdin=}" ;; esac; done
	if ! grep -qx "HEAD $head refs/heads/feature/crumb-tray base-sha" "$input"; then
	  echo "unexpected pre-push input" >&2
	  exit 1
	fi
    if [ "$head" = "new-sha" ]; then exit 0; fi
    echo "pre-push hook"
    echo "src/app.ts(12,3): error TS2339: Property 'crumb' does not exist"
    exit 1 ;;
  "ls-remote origin") if [ -f "` + pushed + `" ]; then printf 'new-sha\trefs/heads/feature/crumb-tray\n'; else printf 'base-sha\trefs/heads/feature/crumb-tray\n'; fi ;;
  "status --porcelain") ;;
  "diff --no-renames") echo "` + changed + `" ;;
  "log --oneline") echo "new-sha fix: satisfy the type check" ;;
  *) echo "unexpected git call: $*" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	fixer := &fakeFixer{onExec: func() {
		if err := os.WriteFile(flag, nil, 0o644); err != nil {
			t.Error(err)
		}
		if outOfBandPush {
			if err := os.WriteFile(pushed, nil, 0o644); err != nil {
				t.Error(err)
			}
		}
	}}
	return &run{
		p:        &Pipeline{Git: git.New(bin)},
		o:        Options{RepoRoot: dir},
		ctx:      context.Background(),
		rep:      nopReporter{},
		target:   target.Target{BranchOnly: true},
		branch:   "feature/crumb-tray",
		worktree: dir,
		logDir:   dir,
		msgDir:   dir,
		env:      envexec.Env{Worktree: dir},
		fixer:    fixer,
	}, fixer
}

func TestPushBranchRejectsAFailedPushEvenWhenTheRemoteMatches(t *testing.T) {
	dir := t.TempDir()
	pushed := filepath.Join(dir, "pushed")
	bin := filepath.Join(dir, "git")
	script := `#!/bin/sh
set -eu
case "$1 $2" in
  "rev-parse HEAD") echo "head-sha" ;;
  "rev-parse --path-format=absolute") echo "$PWD/.githooks/pre-push" ;;
  "push -q") touch "` + pushed + `"; echo "transport failed"; exit 1 ;;
  "remote get-url") echo "example.invalid:acme/api.git" ;;
  "hook run") exit 0 ;;
  "ls-remote origin") if [ -f "` + pushed + `" ]; then printf 'head-sha\trefs/heads/feature/crumb-tray\n'; else printf 'base-sha\trefs/heads/feature/crumb-tray\n'; fi ;;
  *) echo "unexpected git call: $*" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &run{
		p: &Pipeline{Git: git.New(bin)}, o: Options{RepoRoot: dir}, ctx: context.Background(), rep: nopReporter{},
		target: target.Target{BranchOnly: true}, branch: "feature/crumb-tray", worktree: dir, logDir: dir,
	}
	err := r.pushBranch()
	var rejected *pushRejection
	if !errors.As(err, &rejected) || !strings.Contains(err.Error(), "transport failed") {
		t.Fatalf("err = %v, want the original failed push", err)
	}
}

func TestPushBranchWithFixesAcceptsAnUnchangedHeadAlreadyOnTheRemote(t *testing.T) {
	r := noCommitPushFixRun(t, "head-sha")
	if err := r.pushBranchWithFixes(); err != nil {
		t.Fatalf("matching remote after transient hook failure: %v", err)
	}
	if r.headSHA != "head-sha" {
		t.Fatalf("accepted head = %q, want head-sha", r.headSHA)
	}
}

func TestPushBranchWithFixesStillRejectsNoProgressBeforeTheRemoteHasTheHead(t *testing.T) {
	r := noCommitPushFixRun(t, "base-sha")
	err := r.pushBranchWithFixes()
	if !errors.Is(err, ErrNoProgress) {
		t.Fatalf("err = %v, want ErrNoProgress", err)
	}
}

func writeDependencyFixture(t *testing.T, dir string, installed bool) {
	t.Helper()
	frontend := filepath.Join(dir, "frontend")
	if err := os.MkdirAll(frontend, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(frontend, "pnpm-lock.yaml"), []byte("lock"), 0o644); err != nil {
		t.Fatal(err)
	}
	if installed {
		tool := filepath.Join(frontend, "node_modules", "tool")
		if err := os.MkdirAll(filepath.Dir(tool), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(tool, []byte("ready"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func dependencyPushGit(t *testing.T, root, ready, pushed string) string {
	t.Helper()
	bin := filepath.Join(root, "git")
	script := `#!/bin/sh
set -eu
case "$1 $2" in
  "rev-parse HEAD") echo "head-sha" ;;
  "rev-parse --path-format=absolute") echo "$PWD/.githooks/pre-push" ;;
  "remote get-url") echo "example.invalid:acme/api.git" ;;
  "hook run") if [ -f "` + ready + `" ]; then exit 0; fi; echo "tool: command not found"; exit 1 ;;
  "push -q") touch "` + pushed + `" ;;
  "ls-remote origin") if [ -f "` + pushed + `" ]; then printf 'head-sha\trefs/heads/feature/crumb-tray\n'; else printf 'base-sha\trefs/heads/feature/crumb-tray\n'; fi ;;
  "status --porcelain") ;;
  *) echo "unexpected git call: $*" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func dependencyPushRun(t *testing.T, cached bool) (*run, *fakeFixer) {
	t.Helper()
	root := t.TempDir()
	depsRoot := filepath.Join(root, "deps")
	dir := filepath.Join(root, "worktree")
	writeDependencyFixture(t, dir, false)
	if cached {
		donor := filepath.Join(root, "donor")
		writeDependencyFixture(t, donor, true)
		var seedErr error
		trees := 0
		(deps.Cache{Root: depsRoot, Repo: "acme/api", Worktree: donor}).Capture(
			func(err error) { seedErr = err }, func(string) { trees++ })
		if seedErr != nil || trees != 1 {
			t.Fatalf("seed dependency cache: cached %d: %v", trees, seedErr)
		}
	}
	pushed := filepath.Join(root, "pushed")
	ready := filepath.Join(dir, "frontend", "node_modules", "tool")
	fixer := &fakeFixer{onExec: func() { writeDependencyFixture(t, dir, true) }}
	r := &run{
		p:   &Pipeline{Git: git.New(dependencyPushGit(t, root, ready, pushed))},
		o:   Options{Repo: "acme/api", RepoRoot: dir, DepsDir: depsRoot},
		ctx: context.Background(), rep: nopReporter{}, target: target.Target{BranchOnly: true},
		branch: "feature/crumb-tray", worktree: dir, logDir: dir, msgDir: dir,
		env: envexec.Env{Worktree: dir}, fixer: fixer,
	}
	return r, fixer
}

// Installing a missing tool changes only ignored environment state. The
// pipeline must prove that repair by rerunning its own hook.
func TestPushBranchWithFixesRetriesAnEnvironmentOnlyRepair(t *testing.T) {
	r, fixer := dependencyPushRun(t, false)
	if err := r.pushBranchWithFixes(); err != nil {
		t.Fatalf("environment-only push repair: %v", err)
	}
	if len(fixer.prompts) != 1 || r.headSHA != "head-sha" {
		t.Fatalf("fix sessions = %d, pushed head = %q; want 1 and head-sha", len(fixer.prompts), r.headSHA)
	}
	if trees := (deps.Cache{Root: r.o.DepsDir}).Trees(); len(trees) != 1 {
		t.Fatalf("cached dependency trees = %d, want 1", len(trees))
	}
}

func TestPushBranchWithFixesReusesCachedDependenciesBeforeVerification(t *testing.T) {
	r, fixer := dependencyPushRun(t, true)
	if err := r.pushBranchWithFixes(); err != nil {
		t.Fatalf("push with cached dependencies: %v", err)
	}
	if len(fixer.prompts) != 0 {
		t.Fatalf("fix sessions = %d, want none", len(fixer.prompts))
	}
	if _, err := os.Lstat(filepath.Join(r.worktree, "frontend", "node_modules")); !os.IsNotExist(err) {
		t.Fatalf("temporary dependency link survived the push: %v", err)
	}
}

// The whole point of the step: a push the repository's verification refused is
// repaired and pushed, instead of losing every review round of the run.
func TestPushBranchWithFixesRepairsARejectedPush(t *testing.T) {
	r, fixer := pushFixRun(t, "frontend/src/app.ts", false)
	if err := r.pushBranchWithFixes(); err != nil {
		t.Fatalf("push after fix: %v", err)
	}
	if r.headSHA != "new-sha" {
		t.Fatalf("pushed head = %q, want the repaired commit", r.headSHA)
	}
	if r.pushFixTotal != 1 {
		t.Fatalf("push fixes = %d, want 1", r.pushFixTotal)
	}
	if len(fixer.prompts) != 1 || !strings.Contains(fixer.prompts[0], "error TS2339") {
		t.Fatalf("the fix session did not receive the rejection output: %v", fixer.prompts)
	}
}

// Silencing the verification is the shortest way out of a rejected push, so a
// fix that edits the hook configuration stops the run.
func TestPushFixMayNotRewriteTheVerification(t *testing.T) {
	r, _ := pushFixRun(t, "lefthook.yml", false)
	err := r.pushBranchWithFixes()
	if err == nil || !strings.Contains(err.Error(), "lefthook.yml") {
		t.Fatalf("err = %v, want the run stopped over the hook configuration", err)
	}
}

func TestHookStampIgnoresAnotherWorktreeButStillRejectsItsOwnHookChange(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command("git", "init", "-q")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	shared := filepath.Join(dir, ".git", "hooks", "pre-push")
	privateDir := filepath.Join(dir, "private-hooks")
	if err := os.Mkdir(privateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	private := filepath.Join(privateDir, "pre-push")
	for _, path := range []string{shared, private} {
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	r := &run{
		p: &Pipeline{Git: git.New("git")}, ctx: context.Background(), worktree: dir,
		hooksPath: privateDir,
	}
	stamp, err := r.hookStamp()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shared, []byte("#!/bin/sh\necho another-worktree\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.requireHookUnchanged(stamp); err != nil {
		t.Fatalf("shared hook rewrite affected the run: %v", err)
	}
	cmd = exec.Command("git", "config", "core.hooksPath", "other-hooks")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git config core.hooksPath: %v\n%s", err, out)
	}
	if err := r.requireHookUnchanged(stamp); err == nil || !strings.Contains(err.Error(), "pre-push hook changed") {
		t.Fatalf("configured hook path rewrite = %v, want safety refusal", err)
	}
	cmd = exec.Command("git", "config", "--unset", "core.hooksPath")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git config --unset core.hooksPath: %v\n%s", err, out)
	}
	if err := os.WriteFile(private, []byte("#!/bin/sh\necho bypass\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.requireHookUnchanged(stamp); err == nil || !strings.Contains(err.Error(), "pre-push hook changed") {
		t.Fatalf("private hook rewrite = %v, want safety refusal", err)
	}
}

func TestPushFixMayNotPushOutsideThePipeline(t *testing.T) {
	r, _ := pushFixRun(t, "frontend/src/app.ts", true)
	err := r.pushBranchWithFixes()
	if err == nil || !strings.Contains(err.Error(), "out-of-band push") {
		t.Fatalf("err = %v, want the run stopped over the out-of-band push", err)
	}
}

func TestPushFixMayNotRewriteTheGateThroughATestRepair(t *testing.T) {
	dir := t.TempDir()
	pushFixed := filepath.Join(dir, "push-fixed")
	testFixed := filepath.Join(dir, "test-fixed")
	bin := filepath.Join(dir, "git")
	script := `#!/bin/sh
set -eu
if [ -f "` + pushFixed + `" ]; then head=new-sha; else head=old-sha; fi
case "$1 $2" in
  "rev-parse HEAD") echo "$head" ;;
  "rev-parse --path-format=absolute") echo "$PWD/.githooks/pre-push" ;;
  "push -q")
    if [ "$head" = "new-sha" ]; then exit 0; fi
    echo "pre-push hook"
    exit 1 ;;
  "remote get-url") echo "example.invalid:acme/api.git" ;;
  "hook run")
    if [ "$head" = "new-sha" ]; then exit 0; fi
    echo "pre-push hook"
    exit 1 ;;
  "ls-remote origin") printf 'base-sha\trefs/heads/feature/crumb-tray\n' ;;
  "status --porcelain") ;;
  "diff --no-renames")
    if [ -f "` + testFixed + `" ]; then echo ".golangci.yml"; else echo "src/app.ts"; fi ;;
  "log --oneline") echo "new-sha fix: satisfy the type check" ;;
  *) echo "unexpected git call: $*" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	calls := 0
	fixer := &fakeFixer{onExec: func() {
		calls++
		path := pushFixed
		if calls == 2 {
			path = testFixed
		}
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Error(err)
		}
	}}
	r := &run{
		p:        &Pipeline{Git: git.New(bin)},
		o:        Options{RepoRoot: dir, TestCmd: "test -f " + testFixed, MaxCIFixes: 1},
		ctx:      context.Background(),
		rep:      nopReporter{},
		target:   target.Target{BranchOnly: true},
		branch:   "feature/crumb-tray",
		worktree: dir,
		logDir:   dir,
		msgDir:   dir,
		env:      envexec.Env{Worktree: dir},
		fixer:    fixer,
	}
	err := r.pushBranchWithFixes()
	if err == nil || !strings.Contains(err.Error(), ".golangci.yml") {
		t.Fatalf("err = %v, want the run stopped over the test repair gate change", err)
	}
}

// A branch someone else moved is not a repair job: no session may start, and
// the caller sees the original rejection.
func TestPushBranchWithFixesLeavesANonFastForwardAlone(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "git")
	script := `#!/bin/sh
set -eu
case "$1 $2" in
  "rev-parse HEAD") echo "head-sha" ;;
  "push -q")
    echo "! [rejected] feature/crumb-tray -> feature/crumb-tray (non-fast-forward)"
    exit 1 ;;
  "remote get-url") echo "example.invalid:acme/api.git" ;;
  "hook run") exit 0 ;;
  "ls-remote origin") printf 'other-sha\trefs/heads/feature/crumb-tray\n' ;;
  *) echo "unexpected git call: $*" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &run{
		p:        &Pipeline{Git: git.New(bin)},
		o:        Options{RepoRoot: dir},
		ctx:      context.Background(),
		rep:      nopReporter{},
		target:   target.Target{BranchOnly: true},
		branch:   "feature/crumb-tray",
		worktree: dir,
		logDir:   dir,
		msgDir:   dir,
		env:      envexec.Env{Worktree: dir},
	}
	err := r.pushBranchWithFixes()
	var rejected *pushRejection
	if !errors.As(err, &rejected) {
		t.Fatalf("err = %v, want the push rejection itself", err)
	}
	if r.pushFixTotal != 0 {
		t.Fatalf("push fixes = %d, want none", r.pushFixTotal)
	}
}

// A pre-push hook can check that the test gate already passed for the same
// settings. It only can when both see the same environment.
func TestPrePushRunsInTheEnvironmentOfTheTestCommand(t *testing.T) {
	t.Setenv("GOFLAGS", "")
	dir := t.TempDir()
	const show = `echo "$GOFLAGS|$TMPDIR|$QUORUM_BASE_REF"`
	bin := filepath.Join(dir, "git")
	script := "#!/bin/sh\ncase \"$1 $2\" in\n  \"remote get-url\") echo example.invalid:acme/api.git ;;\n  \"hook run\") " + show + " ;;\nesac\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &run{
		ctx: context.Background(), rep: nopReporter{}, worktree: dir, branch: "feature/crumb-tray",
		env: envexec.Env{Worktree: dir, TmpDir: filepath.Join(dir, "tmp"), BaseRef: "origin/parent"},
		o:   Options{TestCmd: show},
	}
	hook, err := r.prePushWithRetry(git.New(bin), "head-sha", "base-sha")
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "tests.log")
	if err := r.runTestCmd(logPath); err != nil {
		t.Fatal(err)
	}
	gate, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if want := "-trimpath|" + r.env.TmpDir + "|origin/parent\n"; hook != want || string(gate) != want {
		t.Fatalf("hook saw %q, test command saw %q, want %q for both", hook, gate, want)
	}
}
