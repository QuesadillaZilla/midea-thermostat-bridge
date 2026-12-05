package main

import (
	"errors"
	"testing"
	"time"
)

func offState() State {
	return State{
		Mode: "off", ModeRaw: 4, Setpoint: 0,
		CurrentRaw: 7000, HeatMax: 86, CoolMin: 60, LogAge: time.Second,
	}
}

func TestPlanModeCmd(t *testing.T) {
	// Off from heat: send power off.
	k, _, _ := planModeCmd(heatState(68), "off", 68)
	if k != cmdPowerOff {
		t.Errorf("off from heat: kind=%q, want %q", k, cmdPowerOff)
	}
	// Off when already off: nothing to send.
	if k, _, _ := planModeCmd(offState(), "off", 68); k != cmdNone {
		t.Errorf("off when off: kind=%q, want none", k)
	}
	// Heat from off: power on at the remembered setpoint.
	k, sp, _ := planModeCmd(offState(), "heat", 67)
	if k != cmdPowerOnHeat || sp != 67 {
		t.Errorf("heat from off: kind=%q sp=%d, want power-on-heat 67", k, sp)
	}
	// Remembered setpoint outside the unit's limits is clamped.
	if _, sp, _ := planModeCmd(offState(), "heat", 99); sp != 86 {
		t.Errorf("setpoint 99 should clamp to 86, got %d", sp)
	}
	// No setpoint known at all: refuse rather than guess.
	if k, _, why := planModeCmd(offState(), "heat", 0); k != cmdNone || why == "" {
		t.Errorf("heat from off with no setpoint: kind=%q why=%q, want refusal", k, why)
	}
	// Cool and auto from off: no captured power-on message, so refuse.
	for _, m := range []string{"cool", "auto"} {
		if k, _, _ := planModeCmd(offState(), m, 67); k != cmdNone {
			t.Errorf("%s from off should be refused, got %q", m, k)
		}
	}
	// While on, heat/cool keep working as before; auto is still refused.
	if k, _, _ := planModeCmd(heatState(68), "cool", 68); k != cmdMode {
		t.Errorf("cool from heat: kind=%q, want %q", k, cmdMode)
	}
	if k, _, _ := planModeCmd(heatState(68), "heat", 68); k != cmdNone {
		t.Errorf("heat when heat: kind=%q, want none", k)
	}
	if k, _, _ := planModeCmd(heatState(68), "auto", 68); k != cmdNone {
		t.Errorf("auto from heat should be refused, got %q", k)
	}
}

func TestOverlayPower(t *testing.T) {
	// Pending power off shows as off.
	s := optimistic{mode: "off"}.overlay(heatState(68))
	if s.Mode != "off" || s.Action != "off" {
		t.Errorf("pending off: mode=%s action=%s", s.Mode, s.Action)
	}
	// Pending power-on-heat at 67 shows heat 67 even though the unit still says off.
	s = optimistic{mode: "heat", tempMode: "heat", temp: 67}.overlay(offState())
	if s.Mode != "heat" || s.Setpoint != 67 {
		t.Errorf("pending on: mode=%s setpoint=%d, want heat 67", s.Mode, s.Setpoint)
	}
}

func TestConfirmWithResend(t *testing.T) {
	// Confirmed on the first try: one send.
	sends := 0
	n, err := confirmWithResend(3, 20*time.Millisecond, 2*time.Millisecond,
		func() error { sends++; return nil }, func() bool { return true })
	if err != nil || n != 1 || sends != 1 {
		t.Errorf("first-try: n=%d sends=%d err=%v", n, sends, err)
	}

	// The screen misses the first send and follows the second (the touchscreen case).
	sends = 0
	n, err = confirmWithResend(3, 20*time.Millisecond, 2*time.Millisecond,
		func() error { sends++; return nil }, func() bool { return sends >= 2 })
	if err != nil || n != 2 || sends != 2 {
		t.Errorf("second-try: n=%d sends=%d err=%v", n, sends, err)
	}

	// Never confirmed: gives up after the attempt limit, reporting not confirmed.
	sends = 0
	n, err = confirmWithResend(3, 10*time.Millisecond, 2*time.Millisecond,
		func() error { sends++; return nil }, func() bool { return false })
	if !errors.Is(err, errNotConfirmed) || n != 3 || sends != 3 {
		t.Errorf("never: n=%d sends=%d err=%v", n, sends, err)
	}

	// A send error stops at once.
	boom := errors.New("boom")
	n, err = confirmWithResend(3, 10*time.Millisecond, 2*time.Millisecond,
		func() error { return boom }, func() bool { return false })
	if !errors.Is(err, boom) || n != 1 {
		t.Errorf("send error: n=%d err=%v", n, err)
	}
}
