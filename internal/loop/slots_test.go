package loop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func slotRun(ctx context.Context, dir string, slots int) *run {
	return &run{
		ctx: ctx, rep: nopReporter{}, root: dir,
		o:      Options{TestSlots: slots, SlotsDir: filepath.Join(dir, "slots")},
		timing: timings{slotPoll: time.Millisecond},
	}
}

func TestTakeTestSlotWaitsUntilAnotherRunReleasesIt(t *testing.T) {
	dir := t.TempDir()
	first, second := slotRun(context.Background(), dir, 1), slotRun(context.Background(), dir, 1)
	second.prog.Phase = PhaseTests

	release, err := first.takeTestSlot()
	if err != nil {
		t.Fatal(err)
	}
	taken := make(chan error, 1)
	go func() {
		again, err := second.takeTestSlot()
		if err == nil {
			again()
		}
		taken <- err
	}()
	select {
	case <-taken:
		t.Fatal("the second run got the only slot while it was taken")
	case <-time.After(50 * time.Millisecond):
	}
	release()
	if err := <-taken; err != nil {
		t.Fatal(err)
	}
	if second.prog.Phase != PhaseTests {
		t.Errorf("phase after the wait = %q, want %q", second.prog.Phase, PhaseTests)
	}
}

func TestTakeTestSlotStopsWaitingWhenTheRunIsCancelled(t *testing.T) {
	dir := t.TempDir()
	release, err := slotRun(context.Background(), dir, 1).takeTestSlot()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := slotRun(ctx, dir, 1).takeTestSlot(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the context error", err)
	}
}

// A slot that cannot be taken says nothing about the code. Handing it to a fix
// session would spend a repair attempt on a log that does not exist.
func TestASlotErrorIsNoTestFailure(t *testing.T) {
	dir := t.TempDir()
	r := slotRun(context.Background(), dir, 1)
	r.logDir = dir
	r.o.TestCmd, r.o.MaxCIFixes = "true", 3
	if err := os.WriteFile(r.o.SlotsDir, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.ensureTestsGreen(); err == nil || errors.Is(err, ErrTestsRed) || r.testFixTotal != 0 {
		t.Fatalf("err = %v after %d test fixes, want the slot error and none", err, r.testFixTotal)
	}
}

// The gate has one owner. A session that also follows a repository's "run every
// check before a push" repeats minutes of work the pipeline is about to do.
func TestStandingRulesLeaveTheConfiguredGateToThePipeline(t *testing.T) {
	target := promptTarget{number: 42, branch: "feature/crumb-tray", offline: true, testCmd: "make check"}
	rules := standingRules(target, true, "")
	for _, want := range []string{"runs this command itself and hands you any failure: make check", "Do not run that command", "Regression tests for your fixes stay required"} {
		if !strings.Contains(rules, want) {
			t.Errorf("rules are missing %q", want)
		}
	}
	target.testCmd = ""
	if strings.Contains(standingRules(target, true, ""), "Do not run that command") {
		t.Error("without a test command nobody else runs the checks, yet the rules forbid them")
	}
}

// The repair prompts must not contradict the gate rule.
func TestRepairPromptsLeaveAGatedPushToThePipeline(t *testing.T) {
	if p := ciFixPrompt(42, "[]", true); !strings.Contains(p, "Do not push") || strings.Contains(p, "commit, and push") {
		t.Errorf("the gated CI fix prompt still asks for a push: %s", p)
	}
	if p := ciFixPrompt(42, "[]", false); !strings.Contains(p, "commit, and push. Do not wait for CI; the pipeline watches") {
		t.Errorf("without a gate the session has to push: %s", p)
	}
	if p := pushFixPrompt("feature/crumb-tray", "red", true); strings.Contains(p, "run the same check yourself") {
		t.Errorf("the gated push fix prompt repeats the gate: %s", p)
	}
}
