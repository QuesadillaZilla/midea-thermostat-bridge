package main

import (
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
	mode     string // requested mode, "" if the command was a temperature
	tempMode string // the mode a temperature command applies to
	temp     int    // requested setpoint, 0 if the command was a mode
}

func modeRaw(mode string) int {
	if mode == "cool" {
		return 2
	}
	return 1 // heat
}

// overlay returns s with the pending command applied.
func (o optimistic) overlay(s State) State {
	if o.mode != "" {
		s.ModeRaw = modeRaw(o.mode)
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
