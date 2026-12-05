// Command midea-thermostat-bridge runs on a rooted Midea M-Station thermostat
// (TinaLinux/ARMv7). It scrapes the vendor debug log for live state, publishes
// it to MQTT with Home Assistant discovery, and (optionally) injects control
// frames into the dev_app SysV message queue so HA can command setpoint/mode.
//
// The thermostat remains the brain: it keeps doing all heat-pump comms,
// scheduling, and fan control. This bridge only reads state and relays
// setpoint/mode commands. Fan is never driven from here.
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Config holds all runtime options (flags / env).
type Config struct {
	Broker          string
	Username        string
	Password        string
	LogFile         string
	LogFileOld      string
	QueuePath       string
	ProjID          int
	Interval        time.Duration
	BaseTopic       string
	DiscoveryPrefix string
	DeviceID        string
	DeviceName      string
	DryRun          bool
	Debounce        time.Duration // quiet period before a temperature command is sent
	ModeGap         time.Duration // minimum time between mode changes
	VerifyWait      time.Duration // how long to wait for the unit to confirm a command
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[mstation] ")

	var cfg Config
	flag.StringVar(&cfg.Broker, "broker", envOr("MQTT_BROKER", "tcp://127.0.0.1:1883"), "MQTT broker URL (tcp://host:1883)")
	flag.StringVar(&cfg.Username, "user", os.Getenv("MQTT_USER"), "MQTT username")
	flag.StringVar(&cfg.Password, "pass", os.Getenv("MQTT_PASS"), "MQTT password")
	flag.StringVar(&cfg.LogFile, "log", "/tmp/.lastlog", "live vendor log file")
	flag.StringVar(&cfg.LogFileOld, "log-old", "/tmp/.lastlog.old", "rotated vendor log file")
	flag.StringVar(&cfg.QueuePath, "queue", "/tmp/dev_msg", "ftok path for the dev_app SysV queue")
	flag.IntVar(&cfg.ProjID, "proj", 1, "ftok project id")
	flag.DurationVar(&cfg.Interval, "interval", 5*time.Second, "state poll interval")
	flag.StringVar(&cfg.BaseTopic, "topic", "midea/thermostat", "MQTT base topic")
	flag.StringVar(&cfg.DiscoveryPrefix, "disc", "homeassistant", "HA MQTT discovery prefix")
	flag.StringVar(&cfg.DeviceID, "id", "midea_mstation_01", "unique device id")
	flag.StringVar(&cfg.DeviceName, "name", "Midea M-Station", "friendly device name")
	flag.BoolVar(&cfg.DryRun, "dry-run", false, "never write control frames; log what would be sent")
	flag.DurationVar(&cfg.Debounce, "debounce", 400*time.Millisecond, "wait this long after the last temperature command before sending")
	flag.DurationVar(&cfg.ModeGap, "mode-gap", 0, "minimum time between mode changes (0 = no limit)")
	flag.DurationVar(&cfg.VerifyWait, "verify-wait", 25*time.Second, "how long to wait for the unit to confirm a command")
	once := flag.Bool("once", false, "parse the log once, print state as JSON, and exit (no MQTT)")
	power := flag.String("power", "", "send ONE power message and exit (no MQTT): off, or heat:<setpointF> (e.g. heat:67)")
	flag.Parse()

	if *power != "" {
		os.Exit(sendPowerOnce(cfg, *power))
	}

	if *once {
		s := ReadState(cfg, State{})
		os.Stdout.Write(append(s.JSON(), '\n'))
		return
	}

	b := NewBridge(cfg)
	if err := b.Connect(); err != nil {
		log.Fatalf("mqtt connect: %v", err)
	}
	defer b.Close()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)

	log.Printf("bridge up: broker=%s topic=%s dry-run=%v", cfg.Broker, cfg.BaseTopic, cfg.DryRun)
	b.PublishState() // immediate first reading

	ticker := time.NewTicker(cfg.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			b.PublishState()
		case <-stop:
			log.Printf("shutting down")
			return
		}
	}
}

// sendPowerOnce sends a single touchscreen-style power message, for testing by
// hand with the bridge service stopped. It returns the process exit code.
func sendPowerOnce(cfg Config, spec string) int {
	ctrl := &Controller{QueuePath: cfg.QueuePath, ProjID: cfg.ProjID, DryRun: cfg.DryRun}
	var err error
	switch {
	case spec == "off":
		err = ctrl.SendPower(false, "", 0)
	case strings.HasPrefix(spec, "heat:"):
		var f int
		if f, err = strconv.Atoi(strings.TrimPrefix(spec, "heat:")); err == nil {
			err = ctrl.SendPower(true, "heat", f)
		}
	default:
		err = fmt.Errorf("unknown -power value %q (use off or heat:<setpointF>)", spec)
	}
	if err != nil {
		log.Printf("power: %v", err)
		return 1
	}
	return 0
}
