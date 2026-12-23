package loop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yungweng/quorum/internal/codex"
	"github.com/yungweng/quorum/internal/envexec"
	"github.com/yungweng/quorum/internal/git"
	"github.com/yungweng/quorum/internal/review"
)

// scopeRun executes a run whose reviews find the given numbers of Blockers and
// whose fix sessions commit one file each. It returns the previous head every
// review built on, "" for a review of the whole change, and the reviewed heads.
func scopeRun(t *testing.T, maxIter int, blockers []int, onReview func(f *baseUpdateRepo, n int)) (scopes, heads []string, res *Result, err error) {
	t.Helper()
	f := newBaseUpdateRepo(t)
	reviewer := reviewerFunc(func(_ context.Context, o review.Options) (*review.Result, error) {
		n := len(heads)
		if n >= len(blockers) {
			t.Errorf("review %d was not expected", n+1)
			return nil, errors.New("unexpected review")
		}
		since := ""
		if o.Previous != nil {
			since = o.Previous.HeadSHA
			if o.Previous.TargetSHA != o.HeadSHA {
				t.Errorf("follow-up pinned to %s, want %s", o.Previous.TargetSHA, o.HeadSHA)
			}
			if o.Previous.Report != "report of "+since {
				t.Errorf("review %d carries %q, want the report of %s", n+1, o.Previous.Report, since)
			}
		}
		scopes, heads = append(scopes, since), append(heads, o.HeadSHA)
		base := f.git(f.worktree, "rev-parse", "origin/main")
		if onReview != nil {
			onReview(f, n+1)
		}
		return &review.Result{
			Findings:    review.Findings{HeadSHA: o.HeadSHA, BaseSHA: base, Blockers: blockers[n]},
			CommentBody: "report of " + o.HeadSHA,
		}, nil
	})
	r := f.run(reviewer, maxIter)
	r.sessionID = "session-under-test"
	r.fixer = codex.Options{Bin: writeTool(t, "codex", `
out=""; prev=""
for a in "$@"; do
  if [ "$prev" = "-o" ]; then out="$a"; fi
  prev="$a"
done
n=$(git rev-list --count HEAD)
echo fix > "fix-$n.txt"
git add . && git commit -q -m "fix $n"
echo done > "$out"`)}
	r.root = t.TempDir()
	r.logDir, r.msgDir = filepath.Join(r.root, "logs"), filepath.Join(r.root, "messages")
	for _, d := range []string{r.logDir, r.msgDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	res, err = r.execute()
	return scopes, heads, res, err
}

func wantScopes(t *testing.T, got, heads []string, followUp ...bool) {
	t.Helper()
	if len(got) != len(followUp) {
		t.Fatalf("%d reviews ran, want %d", len(got), len(followUp))
	}
	for i, narrow := range followUp {
		want := ""
		if narrow {
			want = heads[i-1]
		}
		if got[i] != want {
			t.Errorf("review %d builds on %q, want %q", i+1, got[i], want)
		}
	}
}

// Fixes are reviewed on their own, but a run never ends on such a review alone:
// the whole change is read once more, on the same head and in the same round.
func TestFixesAreReviewedAloneAndTheWholeChangeOnceMoreAtTheEnd(t *testing.T) {
	scopes, heads, res, err := scopeRun(t, 3, []int{2, 1, 0, 0}, nil)
	if err != nil || !res.Converged || res.Rounds != 3 {
		t.Fatalf("result = %+v, %v; want convergence in round 3", res, err)
	}
	wantScopes(t, scopes, heads, false, true, true, false)
	if heads[2] != heads[3] {
		t.Errorf("the final review covered %s, want the clean head %s", heads[3], heads[2])
	}
}

// After the second whole review its fixes only need a follow-up. Another whole
// one after every fix is what kept large changes from ever converging.
func TestFindingsOfTheFinalReviewDoNotStartAThirdWholeReview(t *testing.T) {
	scopes, heads, res, err := scopeRun(t, 3, []int{1, 0, 1, 0}, nil)
	if err != nil || !res.Converged {
		t.Fatalf("result = %+v, %v; want convergence", res, err)
	}
	wantScopes(t, scopes, heads, false, true, false, true)
}

func TestACleanFirstReviewNeedsNoSecondOne(t *testing.T) {
	scopes, heads, res, err := scopeRun(t, 3, []int{0}, nil)
	if err != nil || !res.Converged {
		t.Fatalf("result = %+v, %v; want convergence", res, err)
	}
	wantScopes(t, scopes, heads, false)
}

// A clean follow-up in the last round must not hide what the final review finds.
func TestABlockerInTheFinalReviewOfTheLastRoundDoesNotConverge(t *testing.T) {
	_, _, res, err := scopeRun(t, 2, []int{1, 0, 1}, nil)
	if !errors.Is(err, ErrNotConverged) || res.Converged {
		t.Fatalf("result = %+v, %v; want ErrNotConverged", res, err)
	}
}

// A base merge brings in code no review has seen beside this change.
func TestABaseMergeMakesTheNextReviewCoverTheWholeChange(t *testing.T) {
	scopes, heads, res, err := scopeRun(t, 3, []int{1, 0}, func(f *baseUpdateRepo, n int) {
		if n == 1 {
			f.advanceBase()
		}
	})
	if err != nil || !res.Converged {
		t.Fatalf("result = %+v, %v; want convergence", res, err)
	}
	wantScopes(t, scopes, heads, false, false)
}

// gateRun runs a test command that answers with the given exit codes in turn.
// A fix session would fail the test: the run has no fixer.
func gateRun(t *testing.T, codes string) (*run, func() string) {
	t.Helper()
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	r := &run{
		ctx: context.Background(), rep: nopReporter{}, logDir: dir,
		env: envexec.Env{Worktree: dir},
		p:   &Pipeline{Git: git.New(writeTool(t, "git", ""))},
		o:   Options{MaxCIFixes: 0},
	}
	r.o.TestCmd = `echo x >> '` + calls + `'; n=$(wc -l < '` + calls + `'); set -- ` + codes + `; shift $((n-1)); exit $1`
	return r, func() string {
		data, _ := os.ReadFile(calls)
		return strings.ReplaceAll(string(data), "\n", "")
	}
}

func TestAMovedBaseIsNoTestFailure(t *testing.T) {
	between, calls := gateRun(t, "75")
	if err := between.ensureRoundTestsGreen(); err != nil || calls() != "x" {
		t.Errorf("between rounds: err = %v after %q, want one accepted run", err, calls())
	}
	before, calls := gateRun(t, "75 0")
	if err := before.ensureTestsGreen(); err != nil || calls() != "xx" {
		t.Errorf("before a push: err = %v after %q, want a second run on the current base", err, calls())
	}
	never, calls := gateRun(t, "75 75 75 75")
	if err := never.ensureTestsGreen(); !errors.Is(err, ErrTestsRed) || calls() != "xxx" {
		t.Errorf("a base that keeps moving: err = %v after %q, want ErrTestsRed after three runs", err, calls())
	}
	red, _ := gateRun(t, "1")
	if err := red.ensureRoundTestsGreen(); !errors.Is(err, ErrTestsRed) {
		t.Errorf("a failing check between rounds: err = %v, want ErrTestsRed", err)
	}
}

func TestStandingRulesHandTheQuickCheckToTheSession(t *testing.T) {
	target := promptTarget{number: 42, branch: "feature/crumb-tray", offline: true, testCmd: "make check", quickCheck: "make limits"}
	rules := standingRules(target, true, "")
	for _, want := range []string{"run this command from the worktree root and fix what it reports", "make limits", "Fix the code, never the check"} {
		if !strings.Contains(rules, want) {
			t.Errorf("rules are missing %q", want)
		}
	}
	target.quickCheck = ""
	if strings.Contains(standingRules(target, true, ""), "Quick check") {
		t.Error("the rules announce a quick check that is not configured")
	}
}

func TestAcceptedFollowUpRebuttalGetsWholeReviewInLastRound(t *testing.T) {
	t.Run("online", func(t *testing.T) { checkFollowUpRebuttal(t, Options{}, 0, nil) })
	t.Run("offline", func(t *testing.T) { checkFollowUpRebuttal(t, Options{Offline: true}, 0, nil) })
	t.Run("offline suggestions", func(t *testing.T) { checkFollowUpRebuttal(t, Options{Offline: true, FixSuggestions: true}, 0, nil) })
	t.Run("new finding", func(t *testing.T) { checkFollowUpRebuttal(t, Options{Offline: true}, 1, nil) })
	t.Run("review error", func(t *testing.T) { checkFollowUpRebuttal(t, Options{Offline: true}, 0, review.ErrHeadDrifted) })
}

func checkFollowUpRebuttal(t *testing.T, opts Options, wholeCritical int, wholeErr error) {
	f := newBaseUpdateRepo(t)
	const dispute = "DISPUTED FINDINGS:\n1. The check already exists."
	fixer := &scriptedFixer{steps: []func() string{
		func() string {
			f.git(f.worktree, "commit", "--allow-empty", "-qm", "Fix the first finding")
			return "Fixed."
		},
		func() string { return dispute },
		func() string { return dispute },
		func() string {
			f.git(f.worktree, "commit", "--allow-empty", "-qm", "Fix the new finding")
			return "Fixed the new finding."
		},
	}}
	var scopes, heads []string
	reviewer := reviewerFunc(func(_ context.Context, o review.Options) (*review.Result, error) {
		since := ""
		if o.Previous != nil {
			since = o.Previous.HeadSHA
		}
		scopes, heads = append(scopes, since), append(heads, o.HeadSHA)
		findings := review.Findings{HeadSHA: o.HeadSHA, BaseSHA: f.git(f.worktree, "rev-parse", "origin/main"), Critical: 1}
		comment := "## Critical\n- Check missing."
		if len(heads) == 2 {
			comment += "\n## Suggestions\n- Earlier suggestion\n## Questions\n- Earlier question?"
			findings.Suggestions, findings.Questions = 1, 1
		}
		if len(heads) == 3 && wholeCritical > 0 {
			comment += "\n## Suggestions\n* Earlier suggestion\n- New suggestion\n## Questions\nNone."
			findings.Suggestions = 2
		}
		if len(heads) == 3 && wholeErr != nil {
			return nil, wholeErr
		}
		if len(heads) == 3 && wholeCritical == 0 {
			findings.Critical = 0
			comment = "## Critical\nNone.\n## Suggestions\nNone.\n## Questions\nNone."
		}
		if o.FollowUpReport != "" {
			comment = findings.MergeNonblocking(comment, o.FollowUpReport, "", "")
		}
		return &review.Result{Findings: findings, CommentBody: comment}, nil
	})
	r := f.run(reviewer, 2)
	r.o.Offline, r.o.FixSuggestions = opts.Offline, opts.FixSuggestions
	r.o.DivergenceScan = wholeCritical == 0
	r.fixer, r.msgDir = fixer, t.TempDir()
	res, err := r.execute()
	wantScopes(t, scopes, heads, false, true, false)
	if wholeErr != nil {
		if !errors.Is(err, wholeErr) || res.Converged {
			t.Fatalf("whole review error lost: %+v, %v", res, err)
		}
		return
	}
	if wholeCritical > 0 {
		if !errors.Is(err, ErrNotConverged) || res.Converged || res.DisputeAccepted || fixer.calls != 4 {
			t.Fatalf("new finding ignored: %+v, %v", res, err)
		}
		if strings.Contains(fixer.lastPrompt, "Earlier") || !strings.Contains(fixer.lastPrompt, "New suggestion") || !strings.Contains(fixer.lastPrompt, "Check missing.") || !strings.Contains(fixer.lastPrompt, "## Questions\n\nNone.") {
			t.Fatalf("second prompt repeated or lost findings: %s", fixer.lastPrompt)
		}
		if res.LastFindings.Suggestions != 2 || res.LastFindings.Questions != 1 {
			t.Fatalf("report lost earlier notes: %+v", res.LastFindings)
		}
		return
	}
	if opts.FixSuggestions && (!res.SuggestionCommits || r.headSHA == heads[1] || res.DisputeHeadSHA != heads[1] || res.DisputeCommentPosted) {
		t.Fatalf("rebuttal did not stay on the original head: %+v", res)
	}
	if err != nil || !res.Converged || !res.DisputeAccepted || !strings.Contains(res.DisputeText, "already exists") || res.LastFindings.Blocking() != 0 {
		t.Fatalf("result = %+v, %v", res, err)
	}
	trace := r.divergenceTrace.Rounds[1].DisputedFollowUp
	if trace == nil || trace.Fix == nil || !strings.Contains(trace.Fix.Response, "already exists") {
		t.Fatalf("missing rebuttal trace: %+v", trace)
	}
}

func TestWholeReviewKeepsDistinctFollowUpNotesForTriage(t *testing.T) {
	const prefix = "## Summary\nReport\n## Blockers\nNone.\n## Critical\nNone.\n## Suggestions\n"
	const follow = prefix + "- Shared\n- Extra\n  with detail\n## Questions\n- Why?"
	const whole = prefix + "* Shared\n- Another\n## Questions\nNone."
	f := newBaseUpdateRepo(t)
	r := f.run(reviewerFunc(func(_ context.Context, o review.Options) (*review.Result, error) {
		if o.FinalHead != f.featureSHA || o.FollowUpReport != follow || o.Previous != nil {
			t.Errorf("wrong whole review scope: %+v", o)
		}
		got := review.Findings{HeadSHA: o.HeadSHA}
		body := got.MergeNonblocking(whole, o.FollowUpReport, "", "")
		return &review.Result{Findings: got, CommentBody: body}, nil
	}), 2)
	r.coverage = coverage{head: f.featureSHA, report: follow, followUp: true, whole: 1}
	got, body, err := r.reviewWhole(2)
	if err != nil || got.Suggestions != 3 || got.Questions != 1 || strings.Count(body, "Shared") != 1 || !strings.Contains(body, "Extra\n  with detail") || !strings.Contains(body, "- Why?") || strings.Contains(body, "## Questions\nNone.") || r.coverage.report != body {
		t.Fatalf("merged findings = %+v, %v\n%s", got, err, body)
	}
}

func TestBaseRewindExposesPreviouslyExcludedCommits(t *testing.T) {
	f := newBaseUpdateRepo(t)
	old := f.git(f.worktree, "rev-parse", "origin/main")
	base := f.advanceBase()
	f.git(f.worktree, "merge", "--quiet", "--no-edit", base)
	head := f.git(f.worktree, "rev-parse", "HEAD")
	r := f.run(nil, 2)
	r.coverage.record(review.Findings{BaseSHA: base, HeadSHA: head}, "first report", false)
	f.git(f.worktree, "commit", "--allow-empty", "-qm", "Fix a finding")
	if prev := r.previousReview(); prev == nil || prev.BoundarySHA != base {
		t.Fatalf("expected a follow-up before rewind: %+v", prev)
	}
	f.git(f.worktree, "update-ref", "refs/remotes/origin/main", old, base)
	if prev := r.previousReview(); prev != nil {
		t.Fatalf("follow-up would skip newly exposed commits: %+v", prev)
	}
}

func TestOfflineBaseMergeAcceptsOutdatedTestsOnlyBetweenRounds(t *testing.T) {
	for _, publish := range []bool{false, true} {
		f := newBaseUpdateRepo(t)
		f.advanceBase()
		r := f.run(nil, 2)
		r.o.Offline = true
		r.o.TestCmd = "exit 75"
		if publish {
			if err := r.refreshBaseAfterCIFix(); !errors.Is(err, ErrTestsRed) || r.testRuns != maxOutdatedRuns {
				t.Fatalf("publication gate: %v after %d runs", err, r.testRuns)
			}
		} else if updated, err := r.ensureBaseCurrent(); err != nil || !updated || r.testRuns != 1 {
			t.Fatalf("intermediate merge: updated %v, %v after %d runs", updated, err, r.testRuns)
		}
		if head := f.git(f.origin, "rev-parse", "refs/heads/feature"); head != f.featureSHA {
			t.Fatal("outdated merge was published")
		}
	}
}
