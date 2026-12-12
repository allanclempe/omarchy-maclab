package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/omacom/omarchy-maclab/internal/api"
)

const (
	// DefaultIdleDisplayOffSec is how long a Lab-owned Mac's display stays on
	// without local input or display-requiring lab work before lab-agent turns
	// DPMS off. Set IdleDisplayOffSec to 0 in agent.json to disable.
	DefaultIdleDisplayOffSec = 300

	// displayActivityCooldown keeps the display awake briefly after a GUI test,
	// screenshot, or display-waking exec ends so back-to-back commands do not
	// flap DPMS.
	displayActivityCooldown = 2 * time.Minute

	// displayOverrideTTL bounds an explicit display hold when a Mac is not
	// leased, so a forgotten override never leaves a display lit indefinitely.
	displayOverrideTTL = 4 * time.Hour
)

// displayController is the optional System capability for inspecting and
// toggling display DPMS power and observing local HID input without modifying
// Omarchy or Hyprland configuration.
type displayController interface {
	DisplayStatus(ctx context.Context) (on bool, ok bool)
	SetDisplayPower(ctx context.Context, on bool) error
	WatchInput(ctx context.Context, onActivity func())
}

// displayState holds lab-agent's idle DPMS state machine for Lab-owned Macs.
type displayState struct {
	mu             sync.Mutex
	started        bool
	lastActivity   time.Time
	activeVisual   int
	overrideMode   string // "", "auto", "on", "off"
	overrideUntil  time.Time
	knownValid     bool
	knownOn        bool
	blankedByAgent bool
	wakePending    bool
	wakeup         chan struct{}
}

func (a *Agent) displayIdleTimeout() time.Duration {
	if a.volunteer() {
		return 0
	}
	if a.cfg != nil && a.cfg.IdleDisplayOffSec != nil {
		if *a.cfg.IdleDisplayOffSec <= 0 {
			return 0
		}
		return time.Duration(*a.cfg.IdleDisplayOffSec) * time.Second
	}
	return time.Duration(DefaultIdleDisplayOffSec) * time.Second
}

func (a *Agent) displayController() displayController {
	dc, _ := a.sys.(displayController)
	return dc
}

func (a *Agent) initDisplay() {
	d := &a.display
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.wakeup == nil {
		d.wakeup = make(chan struct{}, 1)
	}
	if !d.started {
		d.started = true
		d.lastActivity = a.clock().Now()
	}
}

func (a *Agent) nudgeDisplay() {
	d := &a.display
	d.mu.Lock()
	ch := d.wakeup
	d.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

// displayHealth returns the last observed display power state for check-in
// health, or nil when unknown or unsupported.
func (a *Agent) displayHealth() *bool {
	d := &a.display
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.knownValid {
		return nil
	}
	v := d.knownOn
	return &v
}

// onLocalInput records keyboard, mouse, or trackpad activity at the Mac.
// Physical input always cancels an explicit "off" override and resets the idle
// timer so lab-agent never blanks the screen on someone using the Mac locally.
func (a *Agent) onLocalInput() {
	if a.volunteer() {
		return
	}
	now := a.clock().Now()
	d := &a.display
	d.mu.Lock()
	d.lastActivity = now
	needWake := d.blankedByAgent
	d.blankedByAgent = false
	if d.overrideMode == api.DisplayOff {
		d.overrideMode = ""
		d.overrideUntil = time.Time{}
		needWake = true
	}
	if needWake {
		d.wakePending = true
	}
	d.mu.Unlock()
	if needWake {
		a.nudgeDisplay()
	}
}

// onHeldChanged clears any explicit display override when the Mac transitions
// between held and free so an earlier override never leaks across Leases.
func (a *Agent) onHeldChanged(wasHeld, held bool) {
	if wasHeld == held {
		return
	}
	d := &a.display
	d.mu.Lock()
	changed := d.overrideMode != ""
	d.overrideMode = ""
	d.overrideUntil = time.Time{}
	d.mu.Unlock()
	if changed {
		a.nudgeDisplay()
	}
}

// needsDisplayForTest reports whether test t needs an active scanout.
// Headless tests (boot-health, compare-facts, suspend-devices, offscreen
// mesa-provider, identity checks, non-GUI scripts) stay dark.
func needsDisplayForTest(t api.TestSpec) bool {
	if t.GUI {
		return true
	}
	if isBench(t.Builtin) {
		return true
	}
	if t.Builtin == "omarchy-m-test" && !t.SkipOnScreen {
		return true
	}
	return false
}

// holdDisplay wakes the display (when supported on a Lab-owned Mac) and keeps
// it awake until the returned release function is called.
func (a *Agent) holdDisplay(ctx context.Context) func() {
	if a.volunteer() {
		return func() {}
	}
	dc := a.displayController()
	if dc == nil {
		return func() {}
	}
	a.initDisplay()
	d := &a.display
	d.mu.Lock()
	d.activeVisual++
	d.blankedByAgent = false
	if d.overrideMode == api.DisplayOff {
		d.overrideMode = ""
		d.overrideUntil = time.Time{}
	}
	d.mu.Unlock()

	if on, ok := dc.DisplayStatus(ctx); ok {
		if !on {
			if err := dc.SetDisplayPower(ctx, true); err != nil {
				a.log.Printf("display wake: %v", err)
			} else {
				on = true
			}
		}
		d.mu.Lock()
		d.knownValid, d.knownOn = true, on
		d.mu.Unlock()
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			now := a.clock().Now()
			timeout := a.displayIdleTimeout()
			cooldown := displayActivityCooldown
			if timeout > 0 && cooldown > timeout {
				cooldown = timeout
			}
			// Position lastActivity so the screen stays on for cooldown after
			// visual work ends, without exceeding a shorter configured timeout.
			activityAt := now
			if timeout > cooldown {
				activityAt = now.Add(-(timeout - cooldown))
			}
			d.mu.Lock()
			if d.activeVisual > 0 {
				d.activeVisual--
			}
			if activityAt.After(d.lastActivity) {
				d.lastActivity = activityAt
			}
			d.mu.Unlock()
			a.nudgeDisplay()
		})
	}
}

// execDisplayOff blanks the display on request for a headless exec command
// (display="off") on a Lab-owned Mac when no visual work is active.
func (a *Agent) execDisplayOff(ctx context.Context) {
	if a.volunteer() {
		return
	}
	_, _, cmdline := a.sys.Identity()
	if IsLabBoot(cmdline) {
		return
	}
	dc := a.displayController()
	if dc == nil {
		return
	}
	a.initDisplay()
	d := &a.display
	d.mu.Lock()
	busy := d.activeVisual > 0
	d.mu.Unlock()
	if busy {
		return
	}
	if on, ok := dc.DisplayStatus(ctx); ok {
		if on {
			if err := dc.SetDisplayPower(ctx, false); err != nil {
				a.log.Printf("display off for exec: %v", err)
				return
			}
			on = false
		}
		d.mu.Lock()
		d.knownValid, d.knownOn = true, on
		d.blankedByAgent = true
		d.mu.Unlock()
	}
}

// setDisplayMode handles api.CmdDisplay for Lab-owned Macs.
func (a *Agent) setDisplayMode(ctx context.Context, args api.DisplayArgs) (api.DisplayResult, error) {
	if a.volunteer() {
		return api.DisplayResult{}, errors.New("a Volunteer's Mac manages its own display")
	}
	if args.Mode == "" {
		args.Mode = api.DisplayAuto
	}
	if !api.ValidDisplayMode(args.Mode) {
		return api.DisplayResult{}, fmt.Errorf("display mode must be auto, on, or off (got %q)", args.Mode)
	}
	dc := a.displayController()
	if dc == nil {
		return api.DisplayResult{}, errors.New("display control is not available on this Mac")
	}
	a.initDisplay()
	res := api.DisplayResult{
		Mode:       args.Mode,
		IdleOffSec: int(a.displayIdleTimeout() / time.Second),
	}
	d := &a.display
	switch args.Mode {
	case api.DisplayOn:
		if err := dc.SetDisplayPower(ctx, true); err != nil {
			return res, err
		}
		now := a.clock().Now()
		d.mu.Lock()
		d.overrideMode = api.DisplayOn
		d.overrideUntil = now.Add(displayOverrideTTL)
		d.lastActivity = now
		d.blankedByAgent = false
		d.knownValid, d.knownOn = true, true
		d.mu.Unlock()
		on := true
		res.DisplayOn = &on
	case api.DisplayOff:
		_, _, cmdline := a.sys.Identity()
		if IsLabBoot(cmdline) {
			return res, errors.New("display off is refused during a Lab boot")
		}
		d.mu.Lock()
		busy := d.activeVisual > 0
		d.mu.Unlock()
		if busy {
			return res, errors.New("display off is refused while a GUI test or screenshot is running")
		}
		if err := dc.SetDisplayPower(ctx, false); err != nil {
			return res, err
		}
		now := a.clock().Now()
		d.mu.Lock()
		d.overrideMode = api.DisplayOff
		d.overrideUntil = now.Add(displayOverrideTTL)
		d.blankedByAgent = true
		d.knownValid, d.knownOn = true, false
		d.mu.Unlock()
		off := false
		res.DisplayOn = &off
	case api.DisplayAuto:
		now := a.clock().Now()
		d.mu.Lock()
		d.overrideMode = ""
		d.overrideUntil = time.Time{}
		d.lastActivity = now
		d.mu.Unlock()
		if on, ok := dc.DisplayStatus(ctx); ok {
			d.mu.Lock()
			d.knownValid, d.knownOn = true, on
			d.mu.Unlock()
			res.DisplayOn = &on
		}
	}
	a.nudgeDisplay()
	return res, nil
}

// displayLoop periodically checks idle time and updates display DPMS power on
// Lab-owned Macs. It stops promptly when ctx ends.
func (a *Agent) displayLoop(ctx context.Context) {
	dc := a.displayController()
	if dc == nil {
		return
	}
	a.initDisplay()
	interval := 10 * time.Second
	if t := a.displayIdleTimeout(); t > 0 && t/4 < interval {
		interval = max(50*time.Millisecond, t/4)
	}
	ticker := a.clock().NewTicker(interval)
	defer ticker.Stop()

	a.displayStep(ctx, dc)
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.display.wakeup:
			a.displayStep(ctx, dc)
		case <-ticker.C():
			a.displayStep(ctx, dc)
		}
	}
}

func (a *Agent) displayStep(ctx context.Context, dc displayController) {
	if a.volunteer() || !a.sys.Alive() {
		return
	}
	on, ok := dc.DisplayStatus(ctx)
	d := &a.display
	if !ok {
		d.mu.Lock()
		d.knownValid = false
		d.mu.Unlock()
		return
	}
	now := a.clock().Now()
	_, _, cmdline := a.sys.Identity()
	labBoot := IsLabBoot(cmdline)
	timeout := a.displayIdleTimeout()

	d.mu.Lock()
	d.knownValid, d.knownOn = true, on
	if d.overrideMode != "" && !d.overrideUntil.IsZero() && !now.Before(d.overrideUntil) {
		d.overrideMode = ""
		d.overrideUntil = time.Time{}
	}
	activeVisual := d.activeVisual
	override := d.overrideMode
	lastActivity := d.lastActivity
	wakePending := d.wakePending
	d.wakePending = false
	d.mu.Unlock()

	switch {
	case activeVisual > 0 || override == api.DisplayOn:
		if !on {
			if err := dc.SetDisplayPower(ctx, true); err != nil {
				a.log.Printf("display wake: %v", err)
				return
			}
			d.mu.Lock()
			d.knownValid, d.knownOn = true, true
			d.blankedByAgent = false
			d.mu.Unlock()
		}
	case labBoot:
		// Never auto-blank on an experimental/candidate kernel boot.
	case override == api.DisplayOff:
		if on {
			if err := dc.SetDisplayPower(ctx, false); err != nil {
				a.log.Printf("display off: %v", err)
				return
			}
			d.mu.Lock()
			d.knownValid, d.knownOn = true, false
			d.blankedByAgent = true
			d.mu.Unlock()
		}
	case wakePending && !on:
		// Local input arrived after lab-agent blanked the screen, yet the
		// compositor did not wake DPMS on its own; act as a safety net.
		if err := dc.SetDisplayPower(ctx, true); err != nil {
			a.log.Printf("display wake after input: %v", err)
			return
		}
		d.mu.Lock()
		d.knownValid, d.knownOn = true, true
		d.mu.Unlock()
	case timeout > 0 && on && now.Sub(lastActivity) >= timeout:
		if err := dc.SetDisplayPower(ctx, false); err != nil {
			a.log.Printf("display idle off: %v", err)
			return
		}
		d.mu.Lock()
		d.knownValid, d.knownOn = true, false
		d.blankedByAgent = true
		d.mu.Unlock()
	}
}

// parseHyprMonitorsDPMS parses `hyprctl monitors -j` output and reports
// whether any enabled monitor currently has DPMS on. ok is false if the JSON
// is invalid or no enabled monitors exist.
func parseHyprMonitorsDPMS(raw []byte) (on bool, ok bool) {
	var mons []struct {
		Disabled   bool `json:"disabled"`
		DPMSStatus bool `json:"dpmsStatus"`
	}
	if err := json.Unmarshal(raw, &mons); err != nil {
		return false, false
	}
	var enabled int
	for _, m := range mons {
		if m.Disabled {
			continue
		}
		enabled++
		if m.DPMSStatus {
			on = true
		}
	}
	if enabled == 0 {
		return false, false
	}
	return on, true
}

// bitSet reports whether bit n is set in a Linux EVIOCGBIT bitmask.
func bitSet(mask []byte, n int) bool {
	if n < 0 || n/8 >= len(mask) {
		return false
	}
	return mask[n/8]&(1<<uint(n%8)) != 0
}

// isHumanInputDevice identifies keyboards, mice, trackpads, and touchscreens
// from Linux EVIOCGBIT masks while ignoring sensors, audio jacks, and power
// switches.
func isHumanInputDevice(evBits, keyBits, relBits, absBits []byte) bool {
	const (
		evKey = 0x01
		evRel = 0x02
		evAbs = 0x03

		relX     = 0x00
		relY     = 0x01
		relWheel = 0x08

		absX           = 0x00
		absY           = 0x01
		absMTPositionX = 0x35

		keyEsc   = 1
		keyEnter = 28
		keyA     = 30
		keySpace = 57
		btnLeft  = 0x110
		btnTouch = 0x14a
	)
	if bitSet(evBits, evRel) && (bitSet(relBits, relX) || bitSet(relBits, relY) || bitSet(relBits, relWheel)) {
		return true
	}
	if bitSet(evBits, evAbs) && (bitSet(absBits, absMTPositionX) || (bitSet(absBits, absX) && bitSet(absBits, absY) && (bitSet(keyBits, btnTouch) || bitSet(keyBits, btnLeft)))) {
		return true
	}
	if bitSet(evBits, evKey) && (bitSet(keyBits, btnLeft) || (bitSet(keyBits, keyA) && (bitSet(keyBits, keyEnter) || bitSet(keyBits, keySpace) || bitSet(keyBits, keyEsc)))) {
		return true
	}
	return false
}
