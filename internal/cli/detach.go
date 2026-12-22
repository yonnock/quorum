package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/yungweng/quorum/internal/prkey"
	"github.com/yungweng/quorum/internal/runtmp"
)

// detachedEnv marks the background child of a --detach run. The child ends its
// log with the exit code, which nobody can collect from the process itself. The
// child gets the same arguments, --detach included, and this keeps it from
// detaching again.
const detachedEnv = "QUORUM_DETACHED"

// detachBabysit starts the same babysit run again in its own session and
// returns. Shells and coding agents stop their background commands after a
// time limit or with the session that started them; an offline run that dies
// that way takes every unpushed round with it.
func (a *app) detachBabysit(argv []string, repo string, number int) int {
	self, err := os.Executable()
	if err != nil {
		return a.die("%v", err)
	}
	logPath := filepath.Join(a.p.RunLogDir, fmt.Sprintf("babysit-%s-pr-%d-%s.log",
		prkey.RepoSlug(repo), number, time.Now().Format("20060102-150405")))
	if err := os.MkdirAll(a.p.RunLogDir, 0o755); err != nil {
		return a.die("%v", err)
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return a.die("%v", err)
	}
	defer logFile.Close()

	cmd := exec.Command(self, append([]string{"babysit"}, argv...)...)
	cmd.Env = append(os.Environ(), detachedEnv+"=1", "TMPDIR="+outerTmpDir(os.TempDir()))
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return a.die("could not start the detached run: %v", err)
	}
	pid := cmd.Process.Pid
	_ = cmd.Process.Release()
	log := shellQuote(logPath)
	// The exit line ends the wait even if the system reused the PID.
	a.out.Printf("detached  pid %d\nlog       %s\nwait      while kill -0 %d 2>/dev/null && ! grep -q '^quorum: exit ' %s; do sleep 20; done; tail -n 40 %s\nstop      kill %d\n",
		pid, logPath, pid, log, log, pid)
	return exitOK
}

// detachTarget refuses a run without a pull request of its own. Such a run
// works on the current branch, and it would read that after this command
// returned: a checkout that switched meanwhile would have the wrong branch
// fixed and pushed.
func detachTarget(number int) error {
	if number < 1 {
		return errors.New("--detach needs a PR number")
	}
	return nil
}

// outerTmpDir leaves the private temp directory of a run that starts a detached
// one. That directory goes away with the outer run, and the detached run
// outlives it.
func outerTmpDir(dir string) string {
	if strings.HasPrefix(filepath.Base(dir), runtmp.Prefix) {
		return filepath.Dir(dir)
	}
	return dir
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
