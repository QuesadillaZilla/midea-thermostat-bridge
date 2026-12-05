package main

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

// Safety guards for the control path. Pure logic (no I/O) so it is unit-tested
// on any platform. The bridge consults these before every command it injects.

// maxStateAge is how old the thermostat's log may be before we refuse to act:
// if the log has stopped updating, we don't know what the unit is doing.
const maxStateAge = 30 * time.Second

// Limits are the setpoint bounds we will ever send, intersected from our own
// hard limits (60-86F) and the limits the unit reports (cooling_min/heating_max).
type Limits struct{ Lo, Hi int }

func limitsFrom(s State) Limits {
	l := Limits{Lo: minTempF, Hi: maxTempF}
	if s.CoolMin > l.Lo && s.CoolMin <= l.Hi {
		l.Lo = s.CoolMin
	}
	if s.HeatMax > 0 && s.HeatMax < l.Hi && s.HeatMax >= l.Lo {
		l.Hi = s.HeatMax
	}
	return l
}

func (l Limits) clamp(t int) int {
	if t < l.Lo {
		return l.Lo
	}
	if t > l.Hi {
		return l.Hi
	}
	return t
}

// checkReady refuses to act on state we can't trust.
func checkReady(s State) error {
	if s.CurrentRaw == 0 {
		return fmt.Errorf("no thermostat state has been read yet")
	}
	if s.LogAge > maxStateAge {
		return fmt.Errorf("thermostat log is stale (last written %s ago)", s.LogAge.Round(time.Second))
	}
	return nil
}

// planTemp decides whether and what temperature to send.
// It refuses unless the unit is in heat or cool (otherwise we would not know
// which setpoint the frame changes), clamps to the unit's limits, and skips
// no-op commands.
func planTemp(s State, req int) (target int, send bool, why string) {
	if s.Mode != "heat" && s.Mode != "cool" {
		return 0, false, fmt.Sprintf("unit mode is %q; refusing to set a temperature", s.Mode)
	}
	l := limitsFrom(s)
	target = l.clamp(req)
	note := ""
	if target != req {
		note = fmt.Sprintf(" (clamped from %d to the unit's %d-%d limits)", req, l.Lo, l.Hi)
	}
	if target == s.Setpoint {
		return target, false, fmt.Sprintf("already at %d F%s; nothing to send", target, note)
	}
	return target, true, fmt.Sprintf("setting %d F (was %d F)%s", target, s.Setpoint, note)
}

// planMode decides whether to send a mode change. Only heat and cool are
// sendable (no captured frame exists for off/auto).
func planMode(s State, req string) (send bool, why string) {
	if req != "heat" && req != "cool" {
		return false, fmt.Sprintf("mode %q is not supported for control (only heat/cool)", req)
	}
	if s.Mode == req {
		return false, fmt.Sprintf("already in %s mode; nothing to send", req)
	}
	return true, fmt.Sprintf("switching mode %s -> %s", s.Mode, req)
}

// ModeLimiter optionally enforces a minimum gap between mode changes. A Gap of
// zero (the default) disables it: manual control is never locked out.
type ModeLimiter struct {
	mu   sync.Mutex
	last time.Time
	Gap  time.Duration
	Now  func() time.Time
}

// Take reports whether a mode change is allowed now. If allowed it records the
// change; otherwise it returns how long to wait.
func (m *ModeLimiter) Take() (ok bool, wait time.Duration) {
	if m.Gap <= 0 {
		return true, 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now
	if m.Now != nil {
		now = m.Now
	}
	t := now()
	if !m.last.IsZero() {
		if since := t.Sub(m.last); since < m.Gap {
			return false, m.Gap - since
		}
	}
	m.last = t
	return true, 0
}

// optimistic is a command we just sent but whose result the unit's log has not
// shown yet. Publishing it immediately keeps HA from flashing the old value
// between the command and the unit's own report. It is only ever used for the
// published copy: guards and verification always use the real state.
type optimistic struct {
	until    time.Time
	hold     time.Duration // how long to show it; 0 = 3 s
	mode     string        // requested mode, "" if the command was a temperature
	tempMode string        // the mode a temperature command applies to
	temp     int           // requested setpoint, 0 if the command was a mode
}

func modeRaw(mode string) int {
	switch mode {
	case "cool":
		return 2
	case "off":
		return 4
	}
	return 1 // heat
}

// overlay returns s with the pending command applied.
func (o optimistic) overlay(s State) State {
	if o.mode != "" {
		s.ModeRaw = modeRaw(o.mode)
		s.derive()
	}
	if o.temp > 0 && s.Mode == o.tempMode {
		if s.Mode == "cool" {
			s.CoolSetpoint = o.temp
		} else {
			s.HeatSetpoint = o.temp
		}
	}
	s.derive()
	return s
}

// Kinds of command a mode request turns into.
const (
	cmdNone        = ""          // nothing to send
	cmdMode        = "mode"      // heat <-> cool frame (unit is on)
	cmdPowerOff    = "power-off" // touchscreen's Off message
	cmdPowerOnHeat = "power-on"  // touchscreen's "turn on in heat" message
)

// planModeCmd decides what a mode request from Home Assistant becomes.
// Off is a power message and not a mode frame. Turning on is only known for
// heat (the only power-on message captured), at lastSetpoint (the last
// setpoint seen while the unit was on), clamped to the unit's limits.
// Anything else is refused, never guessed.
func planModeCmd(s State, req string, lastSetpoint int) (kind string, setpoint int, why string) {
	if req == "off" {
		if s.Mode == "off" {
			return cmdNone, 0, "already off; nothing to send"
		}
		return cmdPowerOff, 0, fmt.Sprintf("switching %s -> off", s.Mode)
	}
	if s.Mode == "off" {
		if req != "heat" {
			return cmdNone, 0, fmt.Sprintf("turning on in %q is not supported (only heat; no power-on message captured for it)", req)
		}
		if lastSetpoint <= 0 {
			return cmdNone, 0, "no setpoint is known yet to turn on with; turn it on once at the unit"
		}
		sp := limitsFrom(s).clamp(lastSetpoint)
		return cmdPowerOnHeat, sp, fmt.Sprintf("turning on in heat at %d F", sp)
	}
	if send, why := planMode(s, req); send {
		return cmdMode, 0, why
	} else {
		return cmdNone, 0, why
	}
}

var errNotConfirmed = errors.New("not confirmed by the unit")

// confirmWithResend sends a command and waits for the unit to show it; if it
// does not within wait, it sends the same command again, up to attempts times.
// This exists because the touchscreen sometimes ignores the first injected
// change after a touchscreen press, and a repeat is accepted (seen on the unit).
// Only for idempotent commands (power on/off). It returns how many sends it made.
func confirmWithResend(attempts int, wait, poll time.Duration, send func() error, applied func() bool) (int, error) {
	for i := 1; i <= attempts; i++ {
		if err := send(); err != nil {
			return i, err
		}
		deadline := time.Now().Add(wait)
		for time.Now().Before(deadline) {
			time.Sleep(poll)
			if applied() {
				return i, nil
			}
		}
	}
	return attempts, errNotConfirmed
}
