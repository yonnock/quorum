package loop

import (
	"fmt"
	"path/filepath"
	"time"

	"github.com/yungweng/quorum/internal/proc"
)

// slotPoll is how often a run that found every slot taken looks again.
const slotPoll = 2 * time.Second

// takeTestSlot waits for one of the machine's test slots and returns its
// release. An error means that no command ran, so it is no test result.
//
// The test command compiles and runs suites, often against one shared test
// database, so several at once make each other slower than they would be in
// turn. Only the command takes a slot. A fix session mostly waits for its model,
// and a run that held a slot meanwhile would block others without using the
// machine. A slot is a kernel file lock, so a killed run gives its slot back.
func (r *run) takeTestSlot() (func(), error) {
	if r.o.TestSlots <= 0 {
		return func() {}, nil
	}
	try := func() (func(), error) {
		for i := 1; i <= r.o.TestSlots; i++ {
			release, held, err := proc.TryLockFile(filepath.Join(r.o.SlotsDir, fmt.Sprintf("slot-%d.lock", i)))
			if err != nil || held {
				return release, err
			}
		}
		return nil, nil
	}
	if release, err := try(); err != nil || release != nil {
		return release, err
	}

	phase := r.prog.Phase
	r.enter(PhaseQueued)
	r.rep.Info(fmt.Sprintf("waiting for a free test slot: %d other test commands are running (TEST_SLOTS)", r.o.TestSlots))
	var release func()
	err := r.waitActivity("waiting for a free test slot", func() error {
		ticker := time.NewTicker(r.timing.slotPollInterval())
		defer ticker.Stop()
		for {
			select {
			case <-r.ctx.Done():
				return r.ctx.Err()
			case <-ticker.C:
			}
			var err error
			if release, err = try(); err != nil || release != nil {
				return err
			}
		}
	})
	if err != nil {
		return nil, err
	}
	r.enter(phase)
	return release, nil
}
