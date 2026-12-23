package review

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/yungweng/quorum/internal/gh"
	"github.com/yungweng/quorum/internal/target"
)

func TestResumeKeepsTheSavedBranchTargetAfterAPRIsOpened(t *testing.T) {
	root := t.TempDir()
	meta := runTarget{
		Schema:     runTargetSchema,
		BaseSHA:    "base-sha",
		Repo:       "acme/api",
		Branch:     "feature/crumb-tray",
		BaseBranch: "main",
		BranchOnly: true,
	}
	if err := writeRunTarget(filepath.Join(root, "target.json"), meta); err != nil {
		t.Fatal(err)
	}

	ghBin := filepath.Join(t.TempDir(), "gh")
	if err := os.WriteFile(ghBin, []byte(`#!/bin/sh
echo "GitHub must not be queried for a saved branch-only target" >&2
exit 1
`), 0o755); err != nil {
		t.Fatal(err)
	}
	o := Options{
		Repo:      "acme/api",
		RepoRoot:  t.TempDir(),
		ResumeRun: root,
	}
	r := &Runner{GH: gh.New(ghBin), Git: fakeReviewGit(t)}

	tgt, run, err := r.resolveRunTarget(context.Background(), &o)
	if err != nil {
		t.Fatal(err)
	}
	if !tgt.BranchOnly || tgt.PR.Number != 0 ||
		tgt.PR.HeadRefName != meta.Branch || tgt.PR.BaseRefName != meta.BaseBranch {
		t.Fatalf("resolved target = %+v", tgt)
	}
	if o.Branch != meta.Branch || o.BaseBranch != meta.BaseBranch || run.root != root {
		t.Fatalf("resume options/run = %+v, %q", o, run.root)
	}
}

func TestResumeRefusesTargetOverrides(t *testing.T) {
	meta := runTarget{
		Schema:     runTargetSchema,
		BaseSHA:    "base-sha",
		Repo:       "acme/api",
		Branch:     "feature/crumb-tray",
		BaseBranch: "main",
		BranchOnly: true,
	}
	for name, o := range map[string]Options{
		"repository": {Repo: "other/api"},
		"PR":         {Repo: "acme/api", Number: 42},
		"branch":     {Repo: "acme/api", Branch: "feature/other"},
		"base":       {Repo: "acme/api", BaseBranch: "develop"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := applyRunTarget(&o, meta); err == nil {
				t.Fatalf("override was accepted: %+v", o)
			}
		})
	}
}

// A run directory without current target metadata cannot prove what it
// reviewed, so resuming it fails as unusable and callers start a fresh run.
func TestResumeRefusesMissingOrOutdatedTargetMetadata(t *testing.T) {
	missing := Options{Repo: "acme/api", RepoRoot: t.TempDir(), ResumeRun: t.TempDir(), Number: 42}
	if _, _, err := (&Runner{}).resolveRunTarget(context.Background(), &missing); !errors.Is(err, ErrResumeUnusable) {
		t.Fatalf("missing metadata: err = %v, want ErrResumeUnusable", err)
	}

	root := t.TempDir()
	pr := gh.FullPR{Number: 42}
	old := runTarget{Schema: 1, Repo: "acme/api", Number: 42,
		Branch: "feature/crumb-tray", BaseBranch: "main", PR: &pr}
	if err := writeRunTarget(filepath.Join(root, "target.json"), old); err != nil {
		t.Fatal(err)
	}
	outdated := Options{Repo: "acme/api", RepoRoot: t.TempDir(), ResumeRun: root, Number: 42}
	if _, _, err := (&Runner{}).resolveRunTarget(context.Background(), &outdated); !errors.Is(err, ErrResumeUnusable) {
		t.Fatalf("schema 1: err = %v, want ErrResumeUnusable", err)
	}
}

func TestRunTargetRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "target.json")
	pr := gh.FullPR{Number: 42}
	want := runTarget{
		Schema:     runTargetSchema,
		BaseSHA:    "base-sha",
		Repo:       "acme/api",
		Number:     42,
		Branch:     "feature/crumb-tray",
		BaseBranch: "main",
		PR:         &pr,
	}
	if err := writeRunTarget(path, want); err != nil {
		t.Fatal(err)
	}
	got, err := readRunTarget(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("metadata = %+v, want %+v", got, want)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"base_branch": "main"`) {
		t.Fatalf("metadata did not persist the base:\n%s", data)
	}
}

func targetForTest(number int, branchOnly bool) target.Target {
	return target.Target{
		BranchOnly: branchOnly,
		PR: gh.FullPR{
			Number:      number,
			HeadRefName: "feature/crumb-tray",
			BaseRefName: "main",
		},
	}
}

// A local-head run reviews a commit only the caller's worktree has. The
// metadata must pin that exact commit so a resume reviews it again instead of
// re-resolving the branch from origin, which never had it - and an online
// run's directory must never satisfy a local-head resume.
func TestRunTargetMetadataPinsALocalHead(t *testing.T) {
	tgt := targetForTest(0, true)
	meta := newRunTarget(Options{Repo: "acme/api", LocalHead: true, HeadSHA: "abc123"}, tgt, "main", "base-sha")
	if meta.LocalHead != "abc123" {
		t.Fatalf("LocalHead = %q, want the pinned sha", meta.LocalHead)
	}
	if err := meta.validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}

	o := Options{Repo: "acme/api", LocalHead: true}
	if err := applyRunTarget(&o, meta); err != nil {
		t.Fatalf("applyRunTarget: %v", err)
	}
	if !o.LocalHead || o.HeadSHA != "abc123" {
		t.Fatalf("resume did not restore the local head: %+v", o)
	}

	other := Options{Repo: "acme/api", LocalHead: true, HeadSHA: "def456"}
	if err := applyRunTarget(&other, meta); err == nil {
		t.Fatal("a different pinned sha was accepted")
	}

	online := newRunTarget(Options{Repo: "acme/api"}, tgt, "main", "base-sha")
	fromOnline := Options{Repo: "acme/api", LocalHead: true}
	if err := applyRunTarget(&fromOnline, online); err == nil {
		t.Fatal("an online run's directory satisfied a local-head resume")
	}

	pr := gh.FullPR{Number: 42, Title: "Keep report context", URL: "https://example.invalid/pr/42"}
	pr.Author.Login = "example-user"
	prMeta := runTarget{Schema: runTargetSchema, BaseSHA: "base-sha", Repo: "acme/api", Number: 42,
		Branch: "feature/crumb-tray", BaseBranch: "main", LocalHead: "abc123", PR: &pr}
	if err := prMeta.validate(); err != nil {
		t.Fatalf("a local PR head did not validate: %v", err)
	}
	prResume := Options{Repo: "acme/api", RepoRoot: t.TempDir(), Number: 42, LocalHead: true}
	if err := applyRunTarget(&prResume, prMeta); err != nil {
		t.Fatalf("a local PR head did not resume: %v", err)
	}
	tgt, _, err := (&Runner{}).resolveRunTarget(context.Background(), &prResume)
	if err != nil {
		t.Fatal(err)
	}
	if tgt.BranchOnly || tgt.PR.Number != pr.Number || tgt.PR.Title != pr.Title || tgt.PR.URL != pr.URL || tgt.PR.Author.Login != pr.Author.Login {
		t.Fatalf("resume lost PR metadata: %+v", tgt)
	}

}

func TestResolveLocalHeadKeepsProvidedPRMetadata(t *testing.T) {
	pr := gh.FullPR{Number: 42, Title: "Keep report context", URL: "https://example.invalid/pr/42"}
	pr.Author.Login = "example-user"
	o := Options{
		Repo: "acme/api", RepoRoot: t.TempDir(), LocalHead: true, LocalPR: &pr,
		Branch: "feature/crumb-tray", HeadSHA: "abc123", BaseBranch: "main",
	}.withDefaults()
	tgt, _, err := (&Runner{}).resolveRunTarget(context.Background(), &o)
	if err != nil {
		t.Fatal(err)
	}
	if tgt.BranchOnly || tgt.PR.Number != 42 || tgt.PR.Title != pr.Title || tgt.PR.URL != pr.URL || tgt.PR.Author.Login != pr.Author.Login {
		t.Fatalf("local target = %+v", tgt)
	}
	if tgt.PR.HeadRefName != o.Branch || tgt.PR.HeadRefOid != o.HeadSHA || tgt.PR.BaseRefName != o.BaseBranch {
		t.Fatalf("local target did not pin the supplied refs: %+v", tgt.PR)
	}
}

// LocalHead without the branch, sha and base is a programming error in the
// caller, and reviewing origin's older head instead would be silent and wrong.
func TestValidateRequiresTheLocalHeadFields(t *testing.T) {
	o := Options{Repo: "acme/api", RepoRoot: "/tmp/x", LocalHead: true}.withDefaults()
	if err := o.validate(); err == nil {
		t.Fatal("an incomplete local-head target validated")
	}
	o.Branch, o.HeadSHA, o.BaseBranch = "feature/crumb-tray", "abc123", "main"
	if err := o.validate(); err != nil {
		t.Fatalf("a complete local-head target failed: %v", err)
	}
}

func TestResumeRequiresMatchingReviewScope(t *testing.T) {
	previous := Previous{HeadSHA: "earlier", TargetSHA: "fix", Report: "a finding"}
	o := Options{Repo: "acme/api", Previous: &previous}
	meta := newRunTarget(o, targetForTest(42, false), "main", "base-sha")
	path := filepath.Join(t.TempDir(), "target.json")
	if err := writeRunTarget(path, meta); err != nil {
		t.Fatal(err)
	}
	saved, err := readRunTarget(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := applyRunTarget(&o, saved); err != nil || o.since() != previous.HeadSHA {
		t.Fatalf("matching resume: %v, since %q", err, o.since())
	}
	for _, scope := range []*Previous{nil, {HeadSHA: "other", TargetSHA: "fix", Report: previous.Report}, {HeadSHA: "earlier", TargetSHA: "fix", Report: "another report"}} {
		o := Options{Repo: meta.Repo, Previous: scope}
		if err := applyRunTarget(&o, saved); err == nil {
			t.Fatalf("accepted incompatible scope %+v", scope)
		}
	}
	saved.Previous = nil
	if err := applyRunTarget(&o, saved); err == nil {
		t.Fatal("accepted a whole review as a follow-up")
	}
}

func TestResumeRejectsRewoundComparisonBoundary(t *testing.T) {
	run, _, _, g, firstBase := fakeVerifier(t, goodComment, false)
	runTestGit(t, run.worktree, "commit", "--allow-empty", "-qm", "Second base")
	base := runTestGit(t, run.worktree, "rev-parse", "HEAD")
	runTestGit(t, run.worktree, "commit", "--allow-empty", "-qm", "Feature")
	tgt := targetForTest(42, false)
	tgt.PR.HeadRefOid = runTestGit(t, run.worktree, "rev-parse", "HEAD")
	// Leave origin/main at the saved tip while only the remote rewinds.
	origin := filepath.Join(t.TempDir(), "origin.git")
	runTestGit(t, run.worktree, "clone", "--bare", "-q", ".", origin)
	runTestGit(t, origin, "update-ref", "refs/heads/main", base)
	runTestGit(t, run.worktree, "remote", "add", "origin", origin)
	runTestGit(t, run.worktree, "fetch", "-q", "origin", "main")
	runTestGit(t, origin, "update-ref", "refs/heads/main", firstBase, base)
	if got := runTestGit(t, run.worktree, "rev-parse", "origin/main"); got != base {
		t.Fatalf("tracking ref = %s, want stale tip %s", got, base)
	}
	o := Options{Repo: "acme/api", RepoRoot: run.worktree, ResumeRun: run.output}
	if err := applyRunTarget(&o, newRunTarget(o, tgt, "main", base)); err != nil {
		t.Fatal(err)
	}
	r := Runner{Git: g}
	if _, _, err := r.checkout(context.Background(), o, run, tgt, "main", "origin/main"); !errors.Is(err, ErrResumeUnusable) {
		t.Fatalf("resume after base rewind: %v", err)
	}
}
