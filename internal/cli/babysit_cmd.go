package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	macnotify "github.com/yungweng/quorum/internal/notify"

	"github.com/yungweng/quorum/internal/automerge"
	"github.com/yungweng/quorum/internal/config"
	"github.com/yungweng/quorum/internal/engine/spec"
	"github.com/yungweng/quorum/internal/git"
	"github.com/yungweng/quorum/internal/history"
	"github.com/yungweng/quorum/internal/loop"
	"github.com/yungweng/quorum/internal/review"
	"github.com/yungweng/quorum/internal/runner"
	"github.com/yungweng/quorum/internal/ui"
	"github.com/yungweng/quorum/internal/usagelimit"

	"golang.org/x/term"
)

var babysitFlags = flagSet{
	"engine": takesValue, "model": takesValue, "effort": takesValue, "reviewers": takesValue,
	"review-engine": takesValue, "review-model": takesValue, "review-effort": takesValue,
	"max-iter": takesValue, "max-ci-fixes": takesValue, "fix-timeout": takesValue,
	"offline": noValue, "online": noValue, "test-cmd": takesValue, "detach": noValue,
	"divergence-scan": noValue, "draft": noValue, "local": noValue,
	"no-resolve-conflicts": noValue, "no-fix-suggestions": noValue, "auto-merge": noValue,
	"sandboxed": noValue, "interactive": noValue, "verbose": noValue, "no-notify": noValue,
	"no-direnv": noValue, "allow-envrc-change": noValue, "keep-worktree": noValue,
	"h": noValue, "help": noValue,
}

// babysitAutoMerge says whether this run may merge. --auto-merge turns the
// configured switch on for one run and never off. A run that posts no review
// can never merge, so asking for both fails instead of ending in a silent
// no-op.
func babysitAutoMerge(cfg config.Config, args *args) (bool, error) {
	if !args.boolean("auto-merge") {
		return cfg.AutoMerge, nil
	}
	if args.boolean("local") {
		return false, errors.New("--auto-merge needs a pull request; --local posts nothing to merge")
	}
	if !cfg.Post {
		return false, errors.New("--auto-merge needs a posted review; POST=0 posts nothing to merge")
	}
	return true, nil
}

func (a *app) cmdBabysit(argv []string) int {
	detached := os.Getenv(detachedEnv) != ""
	// Fix sessions inherit the environment, and a babysit run of their own must
	// not mistake itself for this one.
	if err := os.Unsetenv(detachedEnv); err != nil {
		return a.die("%v", err)
	}
	code := a.babysit(argv, detached)
	if detached {
		a.out.Printf("quorum: exit %d\n", code)
	}
	return code
}

func (a *app) babysit(argv []string, detached bool) int {
	args, err := parseArgs(argv, babysitFlags)
	if err != nil {
		return a.die("%v", err)
	}
	if args.boolean("h", "help") {
		a.babysitUsage()
		return exitOK
	}
	if bad := args.unknown(babysitFlags); len(bad) > 0 {
		return a.die("unknown option: --%s", bad[0])
	}

	t, err := a.findTools()
	if err != nil {
		return a.die("%v", err)
	}
	repoRoot, repo, err := a.hereRepo(t)
	if err != nil {
		return a.die("%v", err)
	}

	// The first positional that looks like a PR is the PR; everything else is
	// extra context for the fix session, which is how babysit behaved.
	number, extraContext, err := resolveBabysitTarget(args.pos, repo)
	if err != nil {
		return a.die("%v", err)
	}
	if args.boolean("local") && number > 0 {
		return a.die("--local works on the current branch; do not pass a PR")
	}
	if args.boolean("offline") && args.boolean("online") {
		return a.die("--offline and --online exclude each other")
	}
	autoMerge, err := babysitAutoMerge(a.cfg, args)
	if err != nil {
		return a.die("%v", err)
	}

	o := runner.LoopOptions(a.cfg, a.p, t, repo, repoRoot, number)
	o.Context = strings.Join(extraContext, " ")
	o.AllowDraft = a.cfg.BabysitDrafts || args.boolean("draft")
	o.Local = args.boolean("local")
	o.ResolveConflicts = o.ResolveConflicts && !args.boolean("no-resolve-conflicts")
	o.FixSuggestions = o.FixSuggestions && !args.boolean("no-fix-suggestions")
	// --auto-merge can turn merging on for this run alone, and a run that
	// merges needs its suggestion round reviewed.
	o.VerifySuggestionRound = autoMerge
	o.DivergenceScan = o.DivergenceScan || args.boolean("divergence-scan")
	if o.MaxIter, err = args.intVal(o.MaxIter, "max-iter"); err != nil {
		return a.die("%v", err)
	}
	if o.MaxCIFixes, err = args.intVal(o.MaxCIFixes, "max-ci-fixes"); err != nil {
		return a.die("%v", err)
	}
	if o.Review.Runs, err = args.intVal(o.Review.Runs, "reviewers"); err != nil {
		return a.die("%v", err)
	}
	if o.FixTimeout, err = args.duration(o.FixTimeout, "fix-timeout"); err != nil {
		return a.die("%v", err)
	}
	o.Engine = args.str(o.Engine, "engine")
	o.Review.Engine = args.str(o.Review.Engine, "review-engine")
	if err := engineBinary(o.Engine, t.Engines, "--engine/FIX_ENGINE"); err != nil {
		return a.die("%v", err)
	}
	if err := engineBinary(o.Review.Engine, t.Engines, "--review-engine/REVIEW_ENGINE"); err != nil {
		return a.die("%v", err)
	}
	o.Model = args.str(o.Model, "model")
	// A configured effort survives only if the engine this run resolved to
	// accepts it: --engine and --review-engine can each point at the other
	// engine's set of levels. One passed on the command line is not dropped:
	// it fails.
	o.Effort = args.str(spec.KnownEffort(o.Engine, o.Effort), "effort")
	o.Review.Model = args.str(o.Review.Model, "review-model")
	o.Review.Effort = args.str(spec.KnownEffort(o.Review.Engine, o.Review.Effort), "review-effort")
	o.Interactive = args.boolean("interactive")
	o.Verbose = args.boolean("verbose")
	o.Out = os.Stdout
	o.KeepWorktree = args.boolean("keep-worktree")
	o.AllowEnvrcChange = args.boolean("allow-envrc-change")
	if args.boolean("sandboxed") {
		o.Bypass = false
	}
	if args.boolean("no-direnv") {
		o.UseDirenv = false
	}
	if o.Rules, err = config.RepoRules(a.p.RulesDir, o.Repo); err != nil {
		return a.die("reading the review rules for %s: %v", o.Repo, err)
	}
	if args.boolean("online") {
		o.Offline = false
	}
	if args.boolean("offline") {
		o.Offline = true
	}
	if args.has("test-cmd") {
		o.TestCmd = args.str("", "test-cmd")
		o.TestCmdSet = true
	} else if o.Offline {
		if o.TestCmd, o.TestCmdSet, err = config.RepoTestCmd(a.p.TestCmdDir, o.Repo); err != nil {
			return a.die("reading the test command for %s: %v", o.Repo, err)
		}
	}
	if o.Offline {
		if o.QuickCheck, o.QuickCheckSet, err = config.RepoQuickCheck(a.p.QuickDir, o.Repo); err != nil {
			return a.die("reading the quick check for %s: %v", o.Repo, err)
		}
	}

	if args.boolean("detach") && !detached {
		if o.Interactive {
			return a.die("--detach and --interactive exclude each other: a detached run has no terminal to ask on")
		}
		if err := detachTarget(number); err != nil {
			return a.die("%v", err)
		}
		if err := o.Validate(); err != nil {
			return a.die("%v", err)
		}
		return a.detachBabysit(argv, repo, number)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	rep := &loopTermReporter{
		out:     a.out,
		notify:  a.cfg.Notify && !args.boolean("no-notify"),
		verbose: args.boolean("verbose"),
	}
	rep.status = a.out.Status()

	client := a.newGH(t.GH)
	pipe := &loop.Pipeline{
		GH:     client,
		Git:    git.New(t.Git),
		Review: &review.Runner{GH: client, Git: git.New(t.Git), Rep: review.NopReporter{}},
		Rep:    rep,
	}
	// Interactive gates need a real terminal. Handing them a closed or piped
	// stdin would make them abort on an immediate EOF, which is confusing; nil
	// makes the reason explicit instead.
	if term.IsTerminal(int(os.Stdin.Fd())) {
		pipe.In = os.Stdin
	}

	a.out.Printf("%s\n", a.out.Bold("quorum "+a.version))
	started := time.Now()
	// A finished run is the only thing that grows the cache, so the next
	// collector has to measure instead of trusting a size from before it.
	defer a.forgetCacheSize()
	rep.Activity("preparing run", 0)
	res, err := pipe.Run(ctx, o)
	rep.ActivityDone()
	var mergeResult automerge.Result
	var mergeErr error
	if err == nil && res != nil {
		merge, skip := automerge.Decide(autoMerge, a.cfg.Post, res.LastFindings.MergeEligible(),
			res.PR.IsDraft, res.SuggestionCommits)
		if skip != "" {
			rep.Info("auto-merge: skipped, " + skip)
		} else if merge {
			rep.Activity("finishing auto-merge", 0)
			finished, finishErr := automerge.Complete(ctx, client, repoRoot, repo, res.PR.Number, res.LastFindings.HeadSHA,
				a.cfg.AutoMergeAuthors, a.cfg.AutoMergeTimeout, nil)
			rep.ActivityDone()
			mergeResult, mergeErr = finished, finishErr
			if mergeErr == nil && mergeResult.Status == automerge.ApprovalRequired {
				a.notifyAction(rep.notify, macnotify.ApprovalRequired(repo, res.PR.Number))
			}
			if mergeErr != nil {
				err = mergeErr
			}
		}
	}

	if err == nil && res != nil && automerge.ReadyNoticeDue(a.cfg.NotifyReadyToMerge, mergeResult.Status,
		res.LastFindings.MergeEligible(), res.PR.IsDraft, res.SuggestionCommits) {
		a.notifyAction(rep.notify, macnotify.ReadyToMerge(repo, res.PR.Number))
		rep.readySent = rep.notify
	}

	a.logRun(babysitHistory(repo, number, started, res, err))
	if res != nil {
		rep.summary(res, err, mergeResult, mergeErr)
	}
	if err != nil {
		return a.babysitExit(err)
	}
	return exitOK
}

// babysitHistory describes a finished fix loop for the history log. A loop
// that stopped before it could resolve its pull request has nothing to name
// itself with, so it reports an empty key and logRun drops it.
func babysitHistory(repo string, number int, started time.Time, res *loop.Result, err error) history.Run {
	run := history.Run{
		Kind:      history.KindBabysit,
		Source:    history.SourceManual,
		StartedAt: started,
		EndedAt:   time.Now(),
		Outcome:   history.Failed,
	}
	if err != nil {
		run.Reason = err.Error()
	}
	if res != nil {
		number = res.PR.Number
		run.Title = res.PR.Title
		run.Author = res.PR.Author.Login
		if res.BranchOnly {
			run.Branch = res.PR.HeadRefName
		}
		run.Rounds = res.Rounds
		run.RunDir = res.RunDir
		// Counts only mean something once a round has actually reviewed, and
		// LastFindings is zero both for a clean review and for a loop that
		// never got that far.
		if res.Rounds > 0 {
			run.Reviewed = true
			run.Blockers = res.LastFindings.Blockers
			run.Critical = res.LastFindings.Critical
			run.Suggestions = res.LastFindings.Suggestions
			run.Questions = res.LastFindings.Questions
			if res.LastFindings.CommentURL != nil {
				run.CommentURL = *res.LastFindings.CommentURL
			}
			if res.DivergenceCommentURL != "" {
				run.CommentURL = res.DivergenceCommentURL
			}
		}
		if res.Converged {
			run.Outcome = history.Converged
			if err == nil {
				run.Reason = ""
			}
		}
	}
	if repo == "" || number == 0 && run.Branch == "" {
		return history.Run{}
	}
	run.Key = history.Key(repo, number, run.Branch)
	return run
}

func resolveBabysitTarget(positionals []string, repo string) (int, []string, error) {
	number := 0
	var extraContext []string
	for _, positional := range positionals {
		if number == 0 {
			if n, argRepo, err := resolvePRArg(positional, repo); err == nil {
				if argRepo != repo {
					return 0, nil, fmt.Errorf("PR URL is for %s, but the current checkout is %s", argRepo, repo)
				}
				number = n
				continue
			}
		}
		extraContext = append(extraContext, positional)
	}
	return number, extraContext, nil
}

func (a *app) babysitExit(err error) int {
	fmt.Fprintf(os.Stderr, "quorum: %v\n", err)
	switch {
	case errors.Is(err, loop.ErrGateAborted):
		return exitGateAborted
	case errors.Is(err, loop.ErrCIRed), errors.Is(err, loop.ErrCIUnconfirmed):
		return exitCIRed
	case errors.Is(err, loop.ErrTestsRed):
		// The local gate is CI's offline counterpart, so scripts that branch on
		// exit 3 keep working.
		return exitCIRed
	case errors.Is(err, loop.ErrNotConverged):
		return exitNotConverged
	case errors.Is(err, loop.ErrNoProgress):
		return exitNoProgress
	case errors.Is(err, loop.ErrDiverged):
		return exitDiverged
	case errors.Is(err, loop.ErrConflicts):
		return exitConflicts
	case errors.Is(err, usagelimit.Err):
		return exitUsageLimit
	default:
		return exitError
	}
}

func (a *app) babysitUsage() { fmt.Print(a.babysitUsageText()) }

func (a *app) babysitUsageText() string {
	return fmt.Sprintf(`Usage:
  quorum babysit [options] [pr-number|pr-url] [extra context...]

Runs the review-fix cycle until a review reports zero Blockers and Critical
findings. Without a PR argument, quorum uses the open PR for the current branch
when one exists. Otherwise it works on the pushed branch and skips PR CI and PR
comments. After a posted PR run converges, a fresh read-only pass writes a local
PR-description candidate for the final state. Extra positional text becomes
context for the fix session.

By default the loop runs offline (LOOP_MODE=offline): reviews and fix rounds
iterate on local commits, the per-repo test command guards each round, and only
a converged run pushes - once - which triggers a single CI run. When CI repairs
move the head after that push, one more review round checks the repaired head.
LOOP_MODE=online or --online restores the old behaviour: push and wait for CI
after every fix round. The test command is resolved in this order: --test-cmd,
the user-local ~/.config/quorum/testcmd/<owner>/<repo>, then the repository's
own .quorum/testcmd. The repo file is read from the base branch, never from
the change under review, so a change cannot weaken or hijack its own gate.
Exit code 75 means that every check passed but the base moved meanwhile: no fix
session starts, and only the gate before the push is run again. A quick check
in ~/.config/quorum/quickcheck/<owner>/<repo> or .quorum/quickcheck is run by
the fix session itself before it ends a step.

The first round reviews the whole change, later rounds the commits since the
last review. Once those are clean, the whole change is reviewed once more.

Draft PRs are refused unless you pass --draft or set BABYSIT_DRAFTS=1. Before
the first review and before reporting ready, quorum fetches the base and merges
it when the branch is behind. Conflicts go through the fix session, and the
merged head is reviewed again. BASE_UPDATE=conflicts merges only when the base
would conflict. RESOLVE_CONFLICTS=0 or --no-resolve-conflicts
turns all automatic base updates off.

When the final review is clean but still lists Suggestions, one last fix round
triages them: it implements the ones worth keeping and skips the rest, without
another review. FIX_SUGGESTIONS=0 or --no-fix-suggestions turns that off. When
that round pushes commits, auto-merge is skipped because the review never saw
them.

--auto-merge approves and merges the reviewed head after a clean final review,
for this run only, as AUTO_MERGE=1 does for every run. AUTO_MERGE_AUTHORS and
AUTO_MERGE_TIMEOUT still apply. Pair it with --no-fix-suggestions when the
merge matters more than the leftover Suggestions.

TEST_SLOTS=N lets at most N test commands of all babysit runs on this machine
work at once; further ones wait for a free slot. --detach returns at once and lets the run continue in its own
session, so a shell or agent that stops its background commands cannot take the
unpushed rounds with it.

The fix sessions run with the engine's sandbox and approvals bypassed by
default (codex: --dangerously-bypass-approvals-and-sandbox, claude:
--dangerously-skip-permissions, grok: --always-approve): they must run tests,
use gh and push, all unattended. Pass --sandboxed to use the engine's own
defaults instead.

Options:
  --engine ENGINE        Engine for the fix sessions: codex, claude or grok. Default: %s
  --model MODEL          Model for the fix sessions. Default: the engine's default
  --effort LEVEL         codex: minimal, low, medium, high, xhigh, max, ultra;
                         claude: low, medium, high, xhigh, max; grok: low, medium, high
  --reviewers N          Reviewer passes per review round. Default: %d
  --review-engine ENGINE Engine for the review rounds. Default: %s
  --review-model MODEL   Model for the review rounds. Default: %s
  --review-effort LEVEL  Effort for the review rounds. Default: %s
  --max-iter N           Max review->fix rounds. Default: %d
  --max-ci-fixes N       Max PR CI fix attempts per green-CI phase. Default: %d
  --fix-timeout DUR      Kill a fix step that runs longer. Default: %s
  --offline              Iterate locally, push once at the end (standing default: LOOP_MODE=offline)
  --online               Push and wait for CI after every fix round (LOOP_MODE=online)
  --test-cmd CMD         Shell command the offline loop runs as its local test gate.
                         Default: ~/.config/quorum/testcmd/<owner>/<repo>, else the
                         repo's .quorum/testcmd on the base branch, else none
  --detach               Continue in the background; print the PID, the log and how
                         to wait for the run. Needs a PR number
  --divergence-scan      Analyze the round history after --max-iter, then stop
  --draft                Work on a draft PR (standing default: BABYSIT_DRAFTS=1)
  --local                Ignore any open PR: review and fix the pushed branch,
                         post nothing to GitHub
  --no-resolve-conflicts Do not update the branch from its base
  --no-fix-suggestions   Skip the suggestion triage round after a clean review
  --auto-merge           Approve and merge the reviewed head after a clean
                         final review (standing default: AUTO_MERGE=1)
  --sandboxed            Use the engine's own sandbox/approval defaults
  --interactive          Ask at gates instead of deciding autonomously
  --verbose              Stream the full output instead of the status line
  --no-notify            Disable completion and action notifications
  --no-direnv            Skip direnv
  --allow-envrc-change   Allow direnv allow when the target changed .envrc
  --keep-worktree        Keep the worktree after success
  -h, --help             Show this help

Exit codes:
  2  aborted at a gate
  3  CI or the local test command still red after --max-ci-fixes attempts, or
     GitHub never confirmed CI for the head
  4  review not converged after --max-iter rounds
  5  a fix step made no progress while its failure remains
  6  the review/fix history contains incompatible decisions
  7  merge conflicts with the base branch remain unresolved
  8  the engine refused: its usage limit is exhausted
`, orText(a.cfg.FixEngine, "codex"), a.cfg.Reviewers,
		orText(a.cfg.ReviewEngine, "codex"),
		modelDefaultText(a.cfg.ReviewEngine, a.cfg.ReviewModel),
		effortDefaultText(a.cfg.ReviewEngine, a.cfg.ReviewEffort),
		a.cfg.MaxIter, a.cfg.MaxCIFixes, durationText(a.cfg.FixTimeout))
}

type loopTermReporter struct {
	out     *ui.Writer
	status  *ui.Status
	notify  bool
	verbose bool
	// readySent records that the ready-to-merge notification went
	// out, so the summary skips its own transient completion notification.
	readySent bool
	// pending holds a finished review round's step facts until its RoundResult
	// arrives a moment later, so the round prints as one line carrying model,
	// duration and findings instead of two lines repeating each other.
	pending struct {
		label   string
		model   spec.Model
		elapsed time.Duration
	}
	hasPending bool
	active     struct {
		label   string
		elapsed time.Duration
		shown   bool
	}
	// ciReview is the side review the current CI wait last printed on a
	// terminal-less run.
	ciReview string
}

// reviewRoundLabel matches exactly the step labels that a RoundResult follows.
// Discarded, resumed or fresh retries carry a suffix and print on their own.
var reviewRoundLabel = regexp.MustCompile(`^Review round \d+$`)

// flushPending prints a held review-round line whose RoundResult never came,
// which happens when the run fails between the review and its result.
func (l *loopTermReporter) flushPending() {
	if !l.hasPending {
		return
	}
	l.hasPending = false
	l.out.Printf("%s\n", l.stepLine(l.out.Green(l.out.SymOK()), l.pending.label,
		l.pending.model.Tag(), ui.Duration(l.pending.elapsed)))
}

// stepLine is the one shape every timeline line has: a coloured symbol, the
// label in normal weight, and dim metadata joined by dots. Callers append a
// coloured tail of their own where a line ends in a verdict.
func (l *loopTermReporter) stepLine(sym, label string, meta ...string) string {
	line := sym + " " + label
	if len(meta) > 0 {
		line += l.out.Dim(" · " + strings.Join(meta, " · "))
	}
	return line
}

// callout prints a block the run wants a decision on. Its first line is the
// marker the session wrote; the rest is the session's own text, indented
// under it so it reads as one item of the timeline rather than a new frame.
func (l *loopTermReporter) callout(text string) {
	l.clearActive()
	l.flushPending()
	head, body, _ := strings.Cut(strings.TrimSpace(text), "\n")
	head = strings.TrimSuffix(strings.TrimSpace(head), ":")
	l.out.Printf("%s\n", l.out.Yellow(l.out.SymWarn()+" "+head))
	for _, line := range strings.Split(body, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		l.out.Printf("    %s\n", line)
	}
}

func (l *loopTermReporter) Header(h loop.Header) {
	l.clearActive()
	o := l.out
	o.Rule()
	switch {
	case h.Local:
		o.Row("target", o.Bold(h.Branch)+o.Dim("  ·  local run, any open PR is left alone"))
	case h.BranchOnly:
		o.Row("target", o.Bold(h.Branch)+o.Dim("  ·  no open PR"))
	default:
		o.Row("pr", o.Link(o.Bold(fmt.Sprintf("#%d %s", h.Number, h.Title)), h.URL)+draftTag(o, h.Draft))
		// The URL is spelled out as well: the OSC 8 link above is invisible in
		// terminals without hyperlink support and cannot be copied anywhere.
		if h.URL != "" {
			o.Row("url", o.Link(o.Blue(h.URL), h.URL))
		}
	}
	o.Row("repo", h.Repo)
	o.Row("branch", h.Branch+o.Dim(" → ")+h.Base)
	o.Row("review model", modelDesc(h.Review))
	o.Row("fix model", modelDesc(h.Fix))
	// The sandbox line is the one thing here worth reading twice: bypassed
	// means these sessions push and run tests unattended.
	if h.Bypass {
		o.Row("sandbox", o.Yellow("bypassed")+o.Dim("  unattended tests, gh and push"))
	} else {
		o.Row("sandbox", "engine defaults"+o.Dim("  --sandboxed"))
	}
	mode := "autonomous"
	if h.Interactive {
		mode = "interactive" + o.Dim("  gates ask in the terminal")
	}
	o.Row("mode", mode)
	if h.Offline {
		o.Row("loop", "offline"+o.Dim("  iterate locally, one push and CI run at the end"))
		gate := o.Dim("none configured  ·  --test-cmd, ~/.config/quorum/testcmd/<owner>/<repo>, or " + loop.RepoTestCmdPath + " on the base branch")
		if h.TestCmd != "" {
			gate = h.TestCmd
			if h.TestCmdNote != "" {
				gate += o.Dim("  ·  " + h.TestCmdNote)
			}
		}
		o.Row("test gate", gate)
		if h.QuickCheck != "" {
			o.Row("quick check", h.QuickCheck+o.Dim("  the fix session runs it"))
		}
	} else {
		o.Row("loop", "online"+o.Dim("  push and wait for CI every round"))
	}
	limits := fmt.Sprintf("%d review rounds", h.MaxIter)
	if !h.BranchOnly {
		limits += fmt.Sprintf(", %d CI fixes", h.MaxCIFixes)
	}
	if h.DivergenceScan {
		limits += ", divergence report at limit"
	}
	o.Row("limits", limits+o.Dim(fmt.Sprintf("  ·  %s per fix step", durationText(h.FixTimeout))))
	o.Row("run dir", o.Link(o.Dim(filepath.Base(h.RunDir)), "file://"+h.RunDir))
	o.Rule()
}

func (l *loopTermReporter) Step(title string) {
	l.clearActive()
	l.flushPending()
	l.out.Step(title)
}

func (l *loopTermReporter) StepStart(label string, m spec.Model) {
	if !l.out.Color {
		l.out.Printf("running: %s · %s\n", label, m.Tag())
		return
	}
	l.setActive(label+" · "+m.Tag(), 0)
}

func (l *loopTermReporter) StepTick(label string, m spec.Model, elapsed time.Duration) {
	l.setActive(label+" · "+m.Tag(), elapsed)
}

// StepEnd names the model between the step and its duration. A run has a review
// model and a fix model, the header scrolls away within the first round, and
// which one paid for an hour of wall clock is the question the line is read for.
// A review round's facts are held back and merged into its RoundResult; a
// cancelled round is crossed out, so a rerun of the same number below it does
// not read as the run counting twice. A failed step stays on the timeline in
// red, so the summary's error has a line to point at.
func (l *loopTermReporter) StepEnd(label string, m spec.Model, elapsed time.Duration, ok bool) {
	l.clearActive()
	o := l.out
	dur := ui.Duration(elapsed)
	if !ok {
		o.Printf("%s%s\n", l.stepLine(o.Red(o.SymFail()), label, m.Tag(), dur), o.Red(" · failed"))
		return
	}
	if reviewRoundLabel.MatchString(label) {
		l.pending.label, l.pending.model, l.pending.elapsed = label, m, elapsed
		l.hasPending = true
		return
	}
	if base, found := strings.CutSuffix(label, " (cancelled)"); found {
		o.Printf("%s\n", o.Dim(o.Strike(l.stepLine(o.SymSkip(), base, m.Tag(), dur, "cancelled"))))
		return
	}
	o.Printf("%s\n", l.stepLine(o.Green(o.SymOK()), label, m.Tag(), dur))
}

func (l *loopTermReporter) Activity(label string, elapsed time.Duration) {
	if !l.out.Color {
		if elapsed == 0 {
			l.out.Printf("running: %s\n", label)
		}
		return
	}
	l.setActive(label, elapsed)
}

func (l *loopTermReporter) ActivityDone() { l.clearActive() }

func (l *loopTermReporter) setActive(label string, elapsed time.Duration) {
	if l.verbose {
		return
	}
	l.active.label = label
	l.active.elapsed = elapsed
	l.active.shown = true
	l.liveStatus().Spin(label, elapsed)
}

func (l *loopTermReporter) clearActive() {
	l.active.shown = false
	l.liveStatus().Clear()
}

func (l *loopTermReporter) redrawActive() {
	if l.active.shown {
		l.liveStatus().Spin(l.active.label, l.active.elapsed)
	}
}

func (l *loopTermReporter) liveStatus() *ui.Status {
	if l.status == nil {
		l.status = l.out.Status()
	}
	return l.status
}

func (l *loopTermReporter) RoundResult(round int, f review.Findings, clean bool) {
	l.clearActive()
	o := l.out
	verdict := f.Summary()
	if clean {
		verdict = o.Green(verdict)
	} else {
		verdict = o.Red(verdict)
	}
	label := fmt.Sprintf("Review round %d", round)
	var meta []string
	if l.hasPending && l.pending.label == label {
		l.hasPending = false
		meta = []string{l.pending.model.Tag(), ui.Duration(l.pending.elapsed)}
	} else {
		l.flushPending()
	}
	o.Printf("%s%s%s\n", l.stepLine(o.Green(o.SymOK()), label, meta...), o.Dim(" · "), verdict)
}

// CIWait keeps the wait on the transient status line; only a terminal-less run
// records it as a permanent line, once per wait and once per change of the
// review beside it.
func (l *loopTermReporter) CIWait(pr int, elapsed time.Duration, review string) {
	if elapsed == 0 {
		l.flushPending()
	}
	if l.out.Color {
		label := fmt.Sprintf("waiting for CI on PR #%d", pr)
		if review != "" {
			label += " · " + review
		}
		l.setActive(label, elapsed)
		return
	}
	if elapsed == 0 || review != l.ciReview {
		l.ciReview = review
		l.out.Printf("waiting for CI on PR #%d...%s\n", pr, loop.CIWaitNote(review))
	}
}

func (l *loopTermReporter) CIGreen(elapsed time.Duration) {
	l.clearActive()
	o := l.out
	o.Printf("%s\n", l.stepLine(o.Green(o.SymOK()), o.Green("CI green"), ui.Duration(elapsed)))
}

func (l *loopTermReporter) CIRed(attempt, max int) {
	l.clearActive()
	o := l.out
	o.Printf("%s\n", l.stepLine(o.Red(o.SymFail()), o.Red("CI red"), fmt.Sprintf("fix attempt %d/%d", attempt, max)))
}

func (l *loopTermReporter) Info(s string) {
	l.liveStatus().Clear()
	l.flushPending()
	l.out.Printf("  %s\n", l.out.Dim(s))
	l.redrawActive()
}

func (l *loopTermReporter) Warn(s string) {
	l.liveStatus().Clear()
	l.flushPending()
	l.out.Printf("%s\n", l.out.Yellow(l.out.SymWarn()+" "+s))
	l.redrawActive()
}

func (l *loopTermReporter) Questions(text string) { l.callout(text) }
func (l *loopTermReporter) Dispute(text string)   { l.callout(text) }

func (l *loopTermReporter) EnvrcChanged(diff string) {
	l.clearActive()
	l.out.Printf("%s\n", l.out.Yellow(l.out.SymWarn()+" A .envrc file changed inside the worktree"))
	for _, line := range strings.Split(strings.TrimRight(diff, "\n"), "\n") {
		l.out.Printf("    %s\n", line)
	}
}

func (l *loopTermReporter) Prompt(text string) {
	l.clearActive()
	fmt.Println(text)
}

func (l *loopTermReporter) Notify(title, body string) {
	l.out.Bell()
	if l.notify {
		l.out.Notify("quorum: "+title, body)
	}
}

// summary prints the closing block of a run. Its first line is the verdict:
// one symbol and one word say how the run ended, and the dim rest of the line
// says why, so nothing below it has to be read to know whether to act.
func (l *loopTermReporter) summary(res *loop.Result, runErr error, merge automerge.Result, mergeErr error) {
	o := l.out
	l.clearActive()
	l.flushPending()
	o.Printf("\n")
	o.Rule()
	sym, word, detail := l.verdict(res, runErr, merge, mergeErr)
	o.Printf("%s %s  %s\n", sym, o.Bold(word), o.Dim(detail))
	switch {
	case res.Local:
		o.Row("target", o.Bold(res.PR.HeadRefName)+o.Dim("  ·  local run, any open PR was left alone"))
	case res.BranchOnly:
		o.Row("target", o.Bold(res.PR.HeadRefName)+o.Dim("  ·  no open PR"))
	default:
		o.Row("pr", o.Bold(fmt.Sprintf("#%d", res.PR.Number))+"  "+o.Link(o.Blue(res.PR.URL), res.PR.URL))
	}
	o.Row("branch", res.PR.HeadRefName)
	o.Row("duration", ui.Duration(res.Duration))
	l.commitRows(res.RoundLog)
	if res.Divergence != nil {
		o.Row("analysis", res.Divergence.Verdict)
		switch {
		case res.DivergenceCommentURL != "":
			o.Row("report", o.Link(o.Blue(res.DivergenceCommentURL), res.DivergenceCommentURL))
		case res.DivergenceReportPath != "":
			o.Row("report", o.Link(o.Blue(res.DivergenceReportPath), "file://"+res.DivergenceReportPath))
		}
	}
	if res.PRDescriptionFile != "" {
		status := "generated locally"
		switch {
		case res.PRDescriptionUpdated:
			status = "updated"
		case res.PRDescriptionCurrent:
			status = "already current"
		}
		o.Row("description", o.Green(status)+"  "+o.Link(o.Dim(filepath.Base(res.PRDescriptionFile)), "file://"+res.PRDescriptionFile))
	}
	// The rebuttal is on GitHub when it could be posted; only an unposted one
	// is worth repeating here, since the terminal is then its only copy.
	unposted := false
	if res.Converged && res.DisputeAccepted {
		if res.DisputeHeadSHA != "" {
			o.Row("disputed at", res.DisputeHeadSHA)
		}
		switch {
		case res.DisputeCommentURL != "":
			o.Row("rebuttal", o.Link(o.Blue(res.DisputeCommentURL), res.DisputeCommentURL))
		case res.DisputeCommentPosted:
			o.Row("rebuttal", o.Green("posted"))
		case res.BranchOnly || (res.DisputeHeadSHA != "" && (res.SuggestionCommits || res.DisputeHeadSHA != res.LastFindings.HeadSHA)):
			o.Row("rebuttal", "local only")
			unposted = true
		default:
			o.Row("rebuttal", o.Yellow("could not be posted"))
			unposted = true
		}
	}
	if unposted && res.DisputeText != "" {
		l.callout(res.DisputeText)
	}
	o.Rule()

	accepted := ""
	if res.DisputeAccepted {
		accepted = " · Einwände akzeptiert"
	}
	switch {
	case mergeErr != nil:
		l.Notify("Auto-merge failed", fmt.Sprintf("%s ist sauber, konnte aber nicht gemerged werden", babysitTargetLabel(res)))
	case res.Converged && merge.Status == automerge.Merged:
		l.Notify("Merged", babysitTargetLabel(res)+" wurde zusammengeführt"+accepted)
	case res.Converged && merge.Status == automerge.Queued:
		l.Notify("Queued", babysitTargetLabel(res)+" ist in der Merge-Queue"+queuePosition(merge)+accepted)
	case res.Converged && (merge.Status == automerge.ApprovalRequired || l.readySent):
		// The action notification already describes the next step.
		return
	case res.Converged && res.DisputeAccepted:
		l.Notify("Fertig", fmt.Sprintf("%s fertig; Disputes akzeptiert, bereit fuer den manuellen Test", babysitTargetLabel(res)))
	case res.Converged:
		l.Notify("Fertig", fmt.Sprintf("%s ist bereit fuer den manuellen Test", babysitTargetLabel(res)))
	case res.Divergence != nil && res.Divergence.Verdict == loop.DivergenceDiverged:
		l.Notify("Diverged", fmt.Sprintf("%s braucht eine manuelle Designentscheidung", babysitTargetLabel(res)))
	}
}

// verdict picks the symbol, the word and the reason for the summary's first
// line. The cases are checked in the order the old result row used, so the
// same run ends with the same outcome, only said in one word.
func (l *loopTermReporter) verdict(res *loop.Result, runErr error, merge automerge.Result, mergeErr error) (sym, word, detail string) {
	o := l.out
	rounds := fmt.Sprintf("%d round", res.Rounds)
	if res.Rounds != 1 {
		rounds += "s"
	}
	clean := "review clean after " + rounds
	if !res.BranchOnly {
		clean = "CI green · " + clean
	}
	ok := func(word, detail string) (string, string, string) {
		if res.DisputeAccepted {
			detail += " · disputed findings accepted"
		}
		return o.Green(o.SymOK()), o.Green(word), detail
	}
	bad := func(word, detail string) (string, string, string) {
		return o.Red(o.SymFail()), o.Red(word), detail
	}
	switch {
	case mergeErr != nil:
		return bad("FAILED", mergeErr.Error())
	case res.Converged && merge.Status == automerge.Merged:
		return ok("MERGED", clean)
	case res.Converged && merge.Status == automerge.Queued:
		return ok("QUEUED", clean+" · added to the merge queue"+queuePosition(merge))
	case res.Converged && merge.Status == automerge.ApprovalRequired:
		return ok("READY", clean+" · auto-merge needs approval")
	case res.Converged:
		return ok("READY", clean)
	case res.Divergence != nil && res.Divergence.Verdict == loop.DivergenceDiverged:
		return o.Yellow(o.SymWarn()), o.Yellow("DIVERGED"), "manual decision required"
	case errors.Is(runErr, loop.ErrNotConverged):
		return bad("NOT CONVERGED", "after "+rounds)
	case runErr != nil:
		return bad("FAILED", runErr.Error())
	default:
		return bad("FAILED", "")
	}
}

// commitRows lists the commits each fix step pushed, one row per commit with
// the step named on its first line, so the block sits in the same grid as the
// rows around it.
func (l *loopTermReporter) commitRows(log []loop.RoundEntry) {
	width := 0
	for _, r := range log {
		width = max(width, ui.Cells(r.Label))
	}
	label := "commits"
	for _, r := range log {
		name := r.Label
		for _, line := range strings.Split(r.Commits, "\n") {
			l.out.Row(label, ui.Pad(name, width)+"  "+line)
			label, name = "", ""
		}
	}
}

func babysitTargetLabel(res *loop.Result) string {
	if res.BranchOnly {
		return "Branch " + res.PR.HeadRefName
	}
	return fmt.Sprintf("PR #%d", res.PR.Number)
}

// modelDesc names the model and effort a phase will run on. Nothing fills in
// the fix session's model or effort, so an empty one means the engine's CLI
// decides and the row says whose choice it is rather than "engine default",
// which reads as a setting quorum knows.
func modelDesc(m spec.Model) string {
	model, effort := m.Name, m.Effort
	own := spec.Get(m.Engine).Name + "'s own choice"
	switch {
	case model != "" && effort != "":
		return fmt.Sprintf("%s (effort %s)", model, effort)
	case model != "":
		return model
	case effort != "":
		return fmt.Sprintf("%s (effort %s)", own, effort)
	default:
		return own
	}
}
