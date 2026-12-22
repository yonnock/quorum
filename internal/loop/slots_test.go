package loop

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yungweng/quorum/internal/proc"
)

func slotRun(ctx context.Context, dir string, slots int) *run {
	return &run{
		ctx: ctx, rep: nopReporter{}, root: dir,
		o:      Options{TestSlots: slots, SlotsDir: filepath.Join(dir, "slots")},
		timing: timings{slotPoll: time.Millisecond},
	}
}

func TestWithTestSlotWaitsUntilAnotherRunFinishesItsStep(t *testing.T) {
	dir := t.TempDir()
	first, second := slotRun(context.Background(), dir, 1), slotRun(context.Background(), dir, 1)
	second.prog.Phase = PhaseTests

	release, err := first.takeSlot()
	if err != nil {
		t.Fatal(err)
	}
	started, done := make(chan struct{}), make(chan error, 1)
	go func() {
		done <- second.withTestSlot(func() error { close(started); return nil })
	}()
	select {
	case <-started:
		t.Fatal("the second step started while the only slot was taken")
	case <-time.After(50 * time.Millisecond):
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if second.prog.Phase != PhaseTests {
		t.Errorf("phase after the wait = %q, want %q", second.prog.Phase, PhaseTests)
	}
}

func TestWithTestSlotGivesTheSlotBackAfterAFailedStep(t *testing.T) {
	r := slotRun(context.Background(), t.TempDir(), 1)
	boom := errors.New("boom")
	if err := r.withTestSlot(func() error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	release, held, err := proc.TryLockFile(filepath.Join(r.o.SlotsDir, "slot-1.lock"))
	if err != nil || !held {
		t.Fatalf("held = %t, err = %v; the slot is still taken", held, err)
	}
	release()
}

func TestWithTestSlotStopsWaitingWhenTheRunIsCancelled(t *testing.T) {
	dir := t.TempDir()
	release, err := slotRun(context.Background(), dir, 1).takeSlot()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	err = slotRun(ctx, dir, 1).withTestSlot(func() error { t.Error("the step ran"); return nil })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the context error", err)
	}
}

func TestWithoutALimitStepsDoNotWait(t *testing.T) {
	r := slotRun(context.Background(), t.TempDir(), 0)
	if err := r.withTestSlot(func() error { return r.withTestSlot(func() error { return nil }) }); err != nil {
		t.Fatal(err)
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
