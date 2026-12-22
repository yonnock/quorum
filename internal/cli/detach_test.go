package cli

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// A fix session inherits the environment. A babysit run it starts must be able
// to detach on its own.
func TestDetachedMarkerDoesNotReachChildren(t *testing.T) {
	t.Setenv(detachedEnv, "1")
	a := testApp(t)
	var out bytes.Buffer
	a.out = plainWriter(&out)
	if code := a.cmdBabysit([]string{"--help"}); code != exitOK {
		t.Fatalf("exit = %d", code)
	}
	if v, set := os.LookupEnv(detachedEnv); set {
		t.Fatalf("%s is still set to %q", detachedEnv, v)
	}
	if !strings.HasSuffix(out.String(), "quorum: exit 0\n") {
		t.Fatalf("the detached run does not end with its exit code: %q", out.String())
	}
}

// A detached run must not read its target from the checkout later on. A
// negative number would end up there just as a missing one does.
func TestDetachRefusesARunWithoutAPRNumber(t *testing.T) {
	for _, number := range []int{0, -1} {
		if err := detachTarget(number); err == nil {
			t.Errorf("number %d was accepted", number)
		}
	}
	if err := detachTarget(42); err != nil {
		t.Errorf("PR 42 was refused: %v", err)
	}
}

func TestADetachedRunLeavesThePrivateTempDirOfItsStarter(t *testing.T) {
	if got := outerTmpDir("/tmp/quorum-123"); got != "/tmp" {
		t.Errorf("temp dir = %q, want the one around the outer run", got)
	}
	if got := outerTmpDir("/tmp/example"); got != "/tmp/example" {
		t.Errorf("temp dir = %q, want it unchanged", got)
	}
}

func TestShellQuoteKeepsApostrophes(t *testing.T) {
	out, err := exec.Command("/bin/sh", "-c", "printf %s "+shellQuote("/tmp/team's runs")).Output()
	if err != nil || string(out) != "/tmp/team's runs" {
		t.Fatalf("shell read %q, %v", out, err)
	}
}
