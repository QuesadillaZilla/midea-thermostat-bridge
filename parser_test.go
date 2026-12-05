package main

import (
	"os"
	"path/filepath"
	"testing"
)

// Real captured log lines from the M-Station (MTL04-1).
const sampleLog = `
[meiju] something unrelated
[page_ui_refresh_background] mode=1, auto_state=0, fan_state=0, sensor_temp=6900, heatTemperValue=68, coolTemperValue=0, compressor_state=0
dev_app: get_dev_sensor_data] sensor->f_temp = 71.20 humi_val = 39.3
thermostat_ui_dev_state_response] deadband:4, heating_max=86, cooling_min=60, aux_heat_open=0, smart_dehum_open=0, wifi_rssi:42, weather_temp:6.0, available_mode:77
`

func writeTempLog(t *testing.T, body string) Config {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, ".lastlog")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return Config{LogFile: p, LogFileOld: filepath.Join(dir, ".lastlog.old")}
}

func TestReadStateHeating(t *testing.T) {
	st := ReadState(writeTempLog(t, sampleLog), State{})

	if st.CurrentTemp != 69.0 {
		t.Errorf("current temp = %v, want 69.0 (sensor_temp/100)", st.CurrentTemp)
	}
	if st.Mode != "heat" {
		t.Errorf("mode = %q, want heat", st.Mode)
	}
	if st.Setpoint != 68 {
		t.Errorf("setpoint = %d, want 68 (heat setpoint)", st.Setpoint)
	}
	if st.Compressor {
		t.Errorf("compressor = true, want false (compressor_state=0)")
	}
	if st.Action != "idle" {
		t.Errorf("action = %q, want idle (heat, compressor off)", st.Action)
	}
	if st.Humidity != 39.3 {
		t.Errorf("humidity = %v, want 39.3", st.Humidity)
	}
	if st.SensorTemp != 71.2 {
		t.Errorf("sensor f_temp = %v, want 71.2", st.SensorTemp)
	}
	if st.HeatMax != 86 || st.CoolMin != 60 {
		t.Errorf("limits = %d/%d, want 86/60", st.HeatMax, st.CoolMin)
	}
	if st.WifiRSSI != 42 {
		t.Errorf("rssi = %d, want 42", st.WifiRSSI)
	}
	if st.FanRunning {
		t.Errorf("fan_running = true, want false (fan_state=0)")
	}
}

func TestReadStateCoolingActive(t *testing.T) {
	log := "[page_ui_refresh_background] mode=2, auto_state=0, fan_state=2, sensor_temp=7450, heatTemperValue=0, coolTemperValue=72, compressor_state=1\n"
	st := ReadState(writeTempLog(t, log), State{})
	if st.Mode != "cool" {
		t.Errorf("mode = %q, want cool", st.Mode)
	}
	if st.Setpoint != 72 {
		t.Errorf("setpoint = %d, want 72 (cool setpoint)", st.Setpoint)
	}
	if st.CurrentTemp != 74.5 {
		t.Errorf("current = %v, want 74.5", st.CurrentTemp)
	}
	if st.Action != "cooling" {
		t.Errorf("action = %q, want cooling", st.Action)
	}
	if !st.FanRunning {
		t.Errorf("fan_running = false, want true (fan_state=2)")
	}
}

// Carry-forward: a later window missing a field keeps the previous value.
func TestReadStateCarryForward(t *testing.T) {
	cfg := writeTempLog(t, "dev_app: sensor->f_temp = 70.00 humi_val = 41.0\n")
	prev := State{Mode: "heat", ModeRaw: 1, HeatSetpoint: 68, CurrentRaw: 6800}
	st := ReadState(cfg, prev)
	if st.Mode != "heat" || st.Setpoint != 68 {
		t.Errorf("carry-forward lost mode/setpoint: mode=%q setpoint=%d", st.Mode, st.Setpoint)
	}
	if st.Humidity != 41.0 {
		t.Errorf("humidity not updated: %v", st.Humidity)
	}
}

// Captured on the unit by pressing each mode in the app and watching the log:
// auto=0, heat=1, cool=2, off=4 (Heat->Off gave 4 twice; Off->Auto gave 0).
func TestModeStrings(t *testing.T) {
	for raw, want := range map[int]string{0: "auto", 1: "heat", 2: "cool", 4: "off"} {
		if got := modeString(raw); got != want {
			t.Errorf("modeString(%d) = %q, want %q", raw, got, want)
		}
	}
}

func TestAutoModeIsNotOff(t *testing.T) {
	s := State{ModeRaw: 0, HeatSetpoint: 67, CoolSetpoint: 67, CurrentRaw: 6800}
	s.derive()
	if s.Mode != "auto" || s.Action != "idle" {
		t.Errorf("mode 0: mode=%q action=%q, want auto/idle", s.Mode, s.Action)
	}
}
