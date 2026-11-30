package main

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

func heatState(setpoint int) State {
	return State{
		Mode: "heat", ModeRaw: 1, Setpoint: setpoint, HeatSetpoint: setpoint,
		CurrentRaw: 7000, HeatMax: 86, CoolMin: 60, LogAge: time.Second,
	}
}

func TestLimitsFromUnit(t *testing.T) {
	l := limitsFrom(State{HeatMax: 80, CoolMin: 65})
	if l.Lo != 65 || l.Hi != 80 {
		t.Errorf("limits = %d-%d, want 65-80 (unit is stricter than ours)", l.Lo, l.Hi)
	}
	// Unit claims a wider range than our hard 60-86: ours still wins.
	l = limitsFrom(State{HeatMax: 95, CoolMin: 50})
	if l.Lo != 60 || l.Hi != 86 {
		t.Errorf("limits = %d-%d, want 60-86 (hard limits)", l.Lo, l.Hi)
	}
	// Nothing known yet: hard limits.
	l = limitsFrom(State{})
	if l.Lo != 60 || l.Hi != 86 {
		t.Errorf("limits = %d-%d, want 60-86 when state unknown", l.Lo, l.Hi)
	}
}

func TestPlanTemp(t *testing.T) {
	s := heatState(68)

	if target, send, _ := planTemp(s, 70); !send || target != 70 {
		t.Errorf("70 from 68: target=%d send=%v, want 70/true", target, send)
	}
	if _, send, _ := planTemp(s, 68); send {
		t.Error("68 when already 68 should be skipped as a no-op")
	}
	if target, send, why := planTemp(s, 120); !send || target != 86 {
		t.Errorf("120 should clamp to 86: target=%d send=%v (%s)", target, send, why)
	}
	if target, send, _ := planTemp(s, 10); !send || target != 60 {
		t.Errorf("10 should clamp to 60: target=%d send=%v", target, send)
	}
	// Clamped value equal to the current setpoint is a no-op, not a send.
	if _, send, _ := planTemp(heatState(86), 99); send {
		t.Error("99 clamps to 86 which is the current setpoint; should skip")
	}
	// Never set a temperature while off/auto: we wouldn't know which setpoint moves.
	for _, m := range []string{"off", "auto"} {
		off := heatState(68)
		off.Mode = m
		if _, send, _ := planTemp(off, 70); send {
			t.Errorf("mode %q: temperature command should be refused", m)
		}
	}
}

func TestPlanMode(t *testing.T) {
	s := heatState(68)
	if send, _ := planMode(s, "cool"); !send {
		t.Error("heat -> cool should be sent")
	}
	if send, _ := planMode(s, "heat"); send {
		t.Error("heat -> heat should be skipped")
	}
	for _, m := range []string{"off", "auto", "fan_only", ""} {
		if send, _ := planMode(s, m); send {
			t.Errorf("mode %q has no captured frame and must never be sent", m)
		}
	}
}

func TestCheckReady(t *testing.T) {
	if err := checkReady(heatState(68)); err != nil {
		t.Errorf("fresh state should be ready: %v", err)
	}
	if err := checkReady(State{}); err == nil {
		t.Error("never-read state must not be ready")
	}
	stale := heatState(68)
	stale.LogAge = 5 * time.Minute
	if err := checkReady(stale); err == nil {
		t.Error("stale log must not be ready")
	}
}

// ReadState must report the log's real age, and a missing log as very stale.
func TestReadStateLogAge(t *testing.T) {
	cfg := writeTempLog(t, "[page_ui_refresh_background] mode=1, fan_state=0, sensor_temp=7000, heatTemperValue=68, coolTemperValue=0, compressor_state=0\n")
	if st := ReadState(cfg, State{}); checkReady(st) != nil {
		t.Errorf("just-written log should be ready (age %v)", st.LogAge)
	}
	old := time.Now().Add(-10 * time.Minute)
	if err := os.Chtimes(cfg.LogFile, old, old); err != nil {
		t.Fatal(err)
	}
	if st := ReadState(cfg, State{}); checkReady(st) == nil {
		t.Errorf("10-minute-old log should be stale (age %v)", st.LogAge)
	}
	cfg.LogFile = cfg.LogFile + ".missing"
	if st := ReadState(cfg, State{}); checkReady(st) == nil {
		t.Error("missing log should not be ready")
	}
}

func TestModeLimiter(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	m := &ModeLimiter{Gap: time.Minute, Now: func() time.Time { return now }}

	if ok, _ := m.Take(); !ok {
		t.Fatal("first mode change should be allowed")
	}
	now = now.Add(20 * time.Second)
	ok, wait := m.Take()
	if ok {
		t.Fatal("second change after 20s should be refused (gap 60s)")
	}
	if wait != 40*time.Second {
		t.Errorf("wait = %v, want 40s", wait)
	}
	// A refused attempt must not extend the lockout.
	now = now.Add(40 * time.Second)
	if ok, _ := m.Take(); !ok {
		t.Error("change after the full gap should be allowed")
	}
}

// Default (Gap 0): mode changes are never rate limited.
func TestModeLimiterDisabledByDefault(t *testing.T) {
	m := &ModeLimiter{}
	for i := 0; i < 10; i++ {
		if ok, _ := m.Take(); !ok {
			t.Fatalf("change %d was refused with no gap configured", i)
		}
	}
}

func TestOptimisticOverlay(t *testing.T) {
	real := heatState(68)
	real.CoolSetpoint = 65
	real.derive()

	// A pending temperature shows immediately...
	got := optimistic{temp: 69, tempMode: "heat"}.overlay(real)
	if got.Setpoint != 69 || got.Mode != "heat" {
		t.Errorf("pending temp: setpoint=%d mode=%s, want 69/heat", got.Setpoint, got.Mode)
	}
	// ...but never leaks into the real state used by guards.
	if real.Setpoint != 68 {
		t.Errorf("overlay mutated the real state: setpoint=%d", real.Setpoint)
	}
	// A temperature meant for heat is ignored if the unit is already in cool.
	cool := real
	cool.ModeRaw = 2
	cool.derive()
	if got := (optimistic{temp: 70, tempMode: "heat"}).overlay(cool); got.Setpoint != 65 {
		t.Errorf("stale-mode overlay applied: setpoint=%d, want 65", got.Setpoint)
	}
	// A pending mode change shows the other mode and its own setpoint.
	got = optimistic{mode: "cool"}.overlay(real)
	if got.Mode != "cool" || got.Setpoint != 65 {
		t.Errorf("pending mode: mode=%s setpoint=%d, want cool/65", got.Mode, got.Setpoint)
	}
}

// Sensor jitter must not change what we publish to HA.
func TestHAKeyIgnoresJitter(t *testing.T) {
	a := heatState(68)
	a.Humidity, a.SensorTemp, a.WifiRSSI = 42.15, 72.521, 41
	a.derive()
	b := a
	b.Humidity, b.SensorTemp, b.WifiRSSI = 42.41, 72.549, 47
	if a.HAKey() != b.HAKey() {
		t.Errorf("jitter changed the key: %q vs %q", a.HAKey(), b.HAKey())
	}
	// The payload carries whole-percent humidity, not the jittery raw value.
	var got struct {
		Humidity float64 `json:"humidity"`
	}
	if err := json.Unmarshal(a.PublishJSON(), &got); err != nil || got.Humidity != 42 {
		t.Errorf("published humidity = %v (err %v), want whole-percent 42", got.Humidity, err)
	}
	// Real changes must change it.
	c := a
	c.HeatSetpoint = 69
	c.derive()
	if a.HAKey() == c.HAKey() {
		t.Error("a setpoint change did not change the key")
	}
	d := a
	d.Humidity = 43.6
	if a.HAKey() == d.HAKey() {
		t.Error("a 2-point humidity change did not change the key")
	}
}
