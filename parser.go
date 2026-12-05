package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// State is the decoded thermostat state. Fields with json tags are published;
// raw fields (json:"-") are intermediate values kept for carry-forward.
type State struct {
	// Raw values straight from the log.
	ModeRaw       int           `json:"-"` // page_ui_refresh_background mode=   (0=off,1=heat,2=cool,4=auto; confirmed on the unit)
	CurrentRaw    int           `json:"-"` // sensor_temp (displayed temp * 100)
	HeatSetpoint  int           `json:"-"` // heatTemperValue
	CoolSetpoint  int           `json:"-"` // coolTemperValue
	FanRaw        int           `json:"-"` // fan_state (observed 1 while the fan runs, 0 when idle)
	CompressorRaw int           `json:"-"` // compressor_state (0/1)
	FTemp         float64       `json:"-"` // sensor->f_temp (raw sensor, differs from display)
	LogAge        time.Duration `json:"-"` // time since the vendor log was last written

	// Published state.
	CurrentTemp float64 `json:"current_temp"` // °F, matches the on-unit display
	Mode        string  `json:"mode"`         // off|heat|cool|auto
	Action      string  `json:"action"`       // off|idle|heating|cooling
	Setpoint    int     `json:"setpoint"`     // °F target for the active mode
	FanRunning  bool    `json:"fan_running"`  // informational only (never commanded)
	Compressor  bool    `json:"compressor"`
	Humidity    float64 `json:"humidity"`
	HeatMax     int     `json:"heat_max"`
	CoolMin     int     `json:"cool_min"`
	WifiRSSI    int     `json:"wifi_rssi"`
	SensorTemp  float64 `json:"sensor_temp"` // raw f_temp, exposed as diagnostic
}

// NOTE: only mode=1 (heat) and fan_state=0 (auto) were confirmed on-device.
// The rest of these mappings are best-effort and should be verified when the
// unit is cycled through modes/fan speeds. Change here if they differ.
func modeString(raw int) string {
	switch raw {
	case 1:
		return "heat"
	case 2:
		return "cool"
	case 3, 4: // auto was captured as 4; 3 is an unverified guess kept as auto
		return "auto"
	default:
		return "off"
	}
}

var (
	reMode       = regexp.MustCompile(`mode=(\d+)`)
	reSensorTemp = regexp.MustCompile(`sensor_temp=(\d+)`)
	reHeatSet    = regexp.MustCompile(`heatTemperValue=(\d+)`)
	reCoolSet    = regexp.MustCompile(`coolTemperValue=(\d+)`)
	reFan        = regexp.MustCompile(`fan_state=(\d+)`)
	reComp       = regexp.MustCompile(`compressor_state=(\d+)`)
	reFTemp      = regexp.MustCompile(`f_temp\s*=\s*([0-9.]+)`)
	reHumi       = regexp.MustCompile(`humi_val\s*=\s*([0-9.]+)`)
	reHeatMax    = regexp.MustCompile(`heating_max=(\d+)`)
	reCoolMin    = regexp.MustCompile(`cooling_min=(\d+)`)
	reRSSI       = regexp.MustCompile(`wifi_rssi:(\d+)`)
)

func lastInt(re *regexp.Regexp, s string) (int, bool) {
	m := re.FindAllStringSubmatch(s, -1)
	if len(m) == 0 {
		return 0, false
	}
	v, err := strconv.Atoi(m[len(m)-1][1])
	return v, err == nil
}

func lastFloat(re *regexp.Regexp, s string) (float64, bool) {
	m := re.FindAllStringSubmatch(s, -1)
	if len(m) == 0 {
		return 0, false
	}
	v, err := strconv.ParseFloat(m[len(m)-1][1], 64)
	return v, err == nil
}

// readTail returns up to max trailing bytes of a file (the most recent log lines).
func readTail(path string, max int64) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil
	}
	if fi.Size() > max {
		if _, err := f.Seek(fi.Size()-max, io.SeekStart); err != nil {
			return nil
		}
	}
	b, _ := io.ReadAll(f)
	return b
}

// ReadState parses the vendor log and returns the newest decoded state.
// prev carries forward any field not present in the current log window.
func ReadState(cfg Config, prev State) State {
	s := prev
	const window = 128 * 1024
	text := string(readTail(cfg.LogFileOld, window)) + string(readTail(cfg.LogFile, window))

	for _, ln := range strings.Split(text, "\n") {
		switch {
		case strings.Contains(ln, "page_ui_refresh_background"):
			if v, ok := lastInt(reMode, ln); ok {
				s.ModeRaw = v
			}
			if v, ok := lastInt(reSensorTemp, ln); ok {
				s.CurrentRaw = v
			}
			if v, ok := lastInt(reHeatSet, ln); ok {
				s.HeatSetpoint = v
			}
			if v, ok := lastInt(reCoolSet, ln); ok {
				s.CoolSetpoint = v
			}
			if v, ok := lastInt(reFan, ln); ok {
				s.FanRaw = v
			}
			if v, ok := lastInt(reComp, ln); ok {
				s.CompressorRaw = v
			}
		case strings.Contains(ln, "f_temp"):
			if v, ok := lastFloat(reFTemp, ln); ok {
				s.FTemp = v
			}
			if v, ok := lastFloat(reHumi, ln); ok {
				s.Humidity = v
			}
		case strings.Contains(ln, "heating_max") || strings.Contains(ln, "wifi_rssi"):
			if v, ok := lastInt(reHeatMax, ln); ok {
				s.HeatMax = v
			}
			if v, ok := lastInt(reCoolMin, ln); ok {
				s.CoolMin = v
			}
			if v, ok := lastInt(reRSSI, ln); ok {
				s.WifiRSSI = v
			}
		}
	}
	if fi, err := os.Stat(cfg.LogFile); err == nil {
		s.LogAge = time.Since(fi.ModTime())
	} else {
		s.LogAge = 24 * time.Hour
	}
	s.derive()
	return s
}

// derive fills the published fields from the raw ones.
func (s *State) derive() {
	s.Mode = modeString(s.ModeRaw)
	s.FanRunning = s.FanRaw != 0
	s.Compressor = s.CompressorRaw != 0
	s.SensorTemp = s.FTemp
	if s.CurrentRaw > 0 {
		s.CurrentTemp = float64(s.CurrentRaw) / 100.0
	}

	switch s.Mode {
	case "heat":
		s.Setpoint = s.HeatSetpoint
	case "cool":
		s.Setpoint = s.CoolSetpoint
	default:
		if s.HeatSetpoint > 0 {
			s.Setpoint = s.HeatSetpoint
		} else {
			s.Setpoint = s.CoolSetpoint
		}
	}

	switch {
	case s.Mode == "off":
		s.Action = "off"
	case s.Compressor && s.Mode == "cool":
		s.Action = "cooling"
	case s.Compressor:
		s.Action = "heating"
	default:
		s.Action = "idle"
	}
}

// JSON returns the published state payload.
func (s State) JSON() []byte {
	b, _ := json.Marshal(s)
	return b
}

// HAKey identifies the state Home Assistant actually displays. The bridge only
// republishes when this changes (plus a slow heartbeat): HA's thermostat control
// resets a pending button press whenever the entity updates, so publishing
// sensor jitter every couple of seconds made presses randomly fail.
func (s State) HAKey() string {
	return fmt.Sprintf("%s|%d|%s|%.0f|%.0f", s.Mode, s.Setpoint, s.Action, s.CurrentTemp, math.Round(s.Humidity))
}

// PublishJSON is the payload sent to HA: humidity in whole percent and the raw
// sensor temperature to 0.1 F, so tiny sensor changes don't alter the payload.
func (s State) PublishJSON() []byte {
	s.Humidity = math.Round(s.Humidity)
	s.SensorTemp = math.Round(s.SensorTemp*10) / 10
	b, _ := json.Marshal(s)
	return b
}
