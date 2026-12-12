package agent

import (
	"io"
	"log"
	"testing"
	"time"
)

// A reboot asked of a boot that has ended, as the Sim's lab-agent can hear
// one just as the Sim goes down, does not reboot the boot after it.
func TestARebootOfAnEndedBootLeavesTheNextOneUp(t *testing.T) {
	dir := t.TempDir()
	sim := NewSim(dir)
	a := New(&Config{Server: "http://127.0.0.1:1", Secret: "dev_x", WorkDir: dir}, sim, log.New(io.Discard, "", 0))
	reboots := func() int {
		n := 0
		for _, op := range sim.BootOps() {
			if op == "reboot" {
				n++
			}
		}
		return n
	}
	ended, _, _ := sim.Identity()
	sim.Reboot()
	for start := time.Now(); ; time.Sleep(time.Millisecond) {
		if now, _, _ := sim.Identity(); now != ended && sim.Alive() {
			break
		}
		if time.Since(start) > 5*time.Second {
			t.Fatal("the Sim did not come back")
		}
	}
	a.rebootOn(ended)
	if n := reboots(); n != 1 {
		t.Fatalf("a reboot asked of ended boot %s rebooted the next one: %d reboots", ended, n)
	}
	now, _, _ := sim.Identity()
	a.rebootOn(now)
	if n := reboots(); n != 2 {
		t.Fatalf("a reboot asked of the running boot: %d reboots, want 2", n)
	}
}

// A reboot asked of a boot the Sim is still going down from restarts that
// reboot: the boot coming up is never rebooted after the check.
func TestARebootOfABootGoingDownRestartsItsReboot(t *testing.T) {
	sim := NewSim(t.TempDir())
	release := sim.HoldBoots()
	defer release()
	going, _, _ := sim.Identity()
	sim.Reboot()
	if did, err := sim.RebootOn(going); !did || err != nil {
		t.Fatalf("a reboot asked of %s while it goes down: did %v, %v", going, did, err)
	}
	release()
	var up string
	for start := time.Now(); ; time.Sleep(time.Millisecond) {
		if now, _, _ := sim.Identity(); now != going && sim.Alive() {
			up = now
			break
		}
		if time.Since(start) > 5*time.Second {
			t.Fatal("the Sim did not come back")
		}
	}
	time.Sleep(3 * sim.RebootDelay)
	if now, _, _ := sim.Identity(); now != up || !sim.Alive() {
		t.Fatalf("boot %s came up and was rebooted (now %s)", up, now)
	}
	if did, _ := sim.RebootOn(going); did {
		t.Fatalf("a reboot asked of ended boot %s rebooted %s", going, up)
	}
}
