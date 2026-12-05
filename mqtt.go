package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// Bridge ties the log parser, the control path, and MQTT together.
//
// Every command passes through the guards in guard.go (fresh state, mode
// sanity, unit limits, no-op skip, mode rate limit), temperature commands are
// debounced so a dragged HA slider sends one frame, and each sent command is
// verified by reading the unit's state back.
type Bridge struct {
	cfg  Config
	cli  mqtt.Client
	ctrl *Controller

	mu          sync.Mutex // guards state and the debounce fields
	state       State
	tempTimer   *time.Timer
	pendingTemp int

	modeLimit ModeLimiter

	powerMu sync.Mutex // serializes power commands (they can take a minute to confirm)
	lastSP  int        // last setpoint seen while the unit was on; used to turn it back on

	lastRaw   float64 // last raw sensor temperature published (0.1 F)
	lastRawAt time.Time

	lastPub State     // last state we published, to log only changes
	lastKey string    // HAKey of the last published state
	lastAt  time.Time // when we last published
	opt     optimistic
}

func NewBridge(cfg Config) *Bridge {
	return &Bridge{
		cfg: cfg,
		ctrl: &Controller{
			QueuePath: cfg.QueuePath,
			ProjID:    cfg.ProjID,
			DryRun:    cfg.DryRun,
		},
		modeLimit: ModeLimiter{Gap: cfg.ModeGap},
	}
}

func (b *Bridge) stateTopic() string  { return b.cfg.BaseTopic + "/state" }
func (b *Bridge) availTopic() string  { return b.cfg.BaseTopic + "/availability" }
func (b *Bridge) resultTopic() string { return b.cfg.BaseTopic + "/command_result" }
func (b *Bridge) cmdTemp() string     { return b.cfg.BaseTopic + "/set/temperature" }
func (b *Bridge) cmdMode() string     { return b.cfg.BaseTopic + "/set/mode" }
func (b *Bridge) discTopic() string {
	return fmt.Sprintf("%s/climate/%s/config", b.cfg.DiscoveryPrefix, b.cfg.DeviceID)
}

func (b *Bridge) rawTopic() string { return b.cfg.BaseTopic + "/sensor_temp_raw" }
func (b *Bridge) rawDiscTopic() string {
	return fmt.Sprintf("%s/sensor/%s_temp_raw/config", b.cfg.DiscoveryPrefix, b.cfg.DeviceID)
}

func (b *Bridge) Connect() error {
	opts := mqtt.NewClientOptions().
		AddBroker(b.cfg.Broker).
		SetClientID(b.cfg.DeviceID).
		SetAutoReconnect(true).
		SetConnectRetry(true).
		SetConnectRetryInterval(10*time.Second).
		SetKeepAlive(30*time.Second).
		SetWill(b.availTopic(), "offline", 1, true).
		SetOnConnectHandler(b.onConnect)
	if b.cfg.Username != "" {
		opts.SetUsername(b.cfg.Username).SetPassword(b.cfg.Password)
	}
	b.cli = mqtt.NewClient(opts)
	tok := b.cli.Connect()
	if !tok.WaitTimeout(30 * time.Second) {
		return fmt.Errorf("connect timed out")
	}
	return tok.Error()
}

// onConnect (re)publishes discovery, availability, and subscribes to commands.
// Runs on every (re)connect so HA recovers the entity automatically.
func (b *Bridge) onConnect(c mqtt.Client) {
	if tok := c.Publish(b.discTopic(), 1, true, b.discoveryPayload()); tok.Wait() && tok.Error() != nil {
		log.Printf("discovery publish: %v", tok.Error())
	}
	c.Publish(b.rawDiscTopic(), 1, true, b.rawDiscoveryPayload())
	c.Publish(b.availTopic(), 1, true, "online")
	b.mu.Lock()
	b.lastRawAt = time.Time{} // republish the raw reading after a reconnect
	b.mu.Unlock()
	c.Subscribe(b.cmdTemp(), 1, b.onTempCmd)
	c.Subscribe(b.cmdMode(), 1, b.onModeCmd)
	log.Printf("connected; discovery + command subscriptions active")
}

// refresh re-reads the vendor log and returns the newest state.
func (b *Bridge) refresh() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state = ReadState(b.cfg, b.state)
	if (b.state.Mode == "heat" || b.state.Mode == "cool") && b.state.Setpoint > 0 {
		b.lastSP = b.state.Setpoint
	}
	return b.state
}

// heartbeat is how often the state is republished when nothing has changed.
const heartbeat = 60 * time.Second

// PublishState reads the log and publishes the current state (retained), but
// only when something Home Assistant displays has changed, or as a slow
// heartbeat. While a just-sent command is pending, the published copy already
// shows it. Changes to mode/setpoint/action are logged so what HA was told can
// be matched against what the unit did.
func (b *Bridge) PublishState() State {
	s := b.refresh()
	b.mu.Lock()
	if time.Now().Before(b.opt.until) {
		s = b.opt.overlay(s)
	}
	// The raw sensor reading has its own topic, so its 0.1 F changes never touch
	// the climate state (a climate update would reset a pending +/- press in HA).
	raw := math.Round(s.SensorTemp*10) / 10
	rawDue := raw > 0 && (raw != b.lastRaw || time.Since(b.lastRawAt) >= heartbeat)
	if rawDue {
		b.lastRaw, b.lastRawAt = raw, time.Now()
	}
	key := s.HAKey()
	if key == b.lastKey && time.Since(b.lastAt) < heartbeat {
		b.mu.Unlock()
		if rawDue {
			b.cli.Publish(b.rawTopic(), 1, true, fmt.Sprintf("%.1f", raw))
		}
		return s
	}
	changed := s.Mode != b.lastPub.Mode || s.Setpoint != b.lastPub.Setpoint || s.Action != b.lastPub.Action
	b.lastPub, b.lastKey, b.lastAt = s, key, time.Now()
	b.mu.Unlock()
	if rawDue {
		b.cli.Publish(b.rawTopic(), 1, true, fmt.Sprintf("%.1f", raw))
	}
	if changed {
		log.Printf("publishing state: mode=%s setpoint=%d action=%s room=%.0f", s.Mode, s.Setpoint, s.Action, s.CurrentTemp)
	}
	if tok := b.cli.Publish(b.stateTopic(), 1, true, s.PublishJSON()); tok.Wait() && tok.Error() != nil {
		log.Printf("state publish: %v", tok.Error())
	}
	return s
}

// setOptimistic records a command that was just sent and publishes it at once.
func (b *Bridge) setOptimistic(o optimistic) {
	if b.cfg.DryRun {
		return
	}
	if o.hold <= 0 {
		o.hold = 3 * time.Second
	}
	o.until = time.Now().Add(o.hold)
	b.mu.Lock()
	b.opt = o
	b.mu.Unlock()
	b.PublishState()
}

func (b *Bridge) clearOptimistic() {
	b.mu.Lock()
	b.opt = optimistic{}
	b.mu.Unlock()
}

// result records the outcome of a command (log + non-retained MQTT message).
func (b *Bridge) result(kind, requested, outcome string) {
	log.Printf("command %s=%s: %s", kind, requested, outcome)
	payload, _ := json.Marshal(map[string]string{
		"time":      time.Now().Format(time.RFC3339),
		"command":   kind,
		"requested": requested,
		"result":    outcome,
	})
	b.cli.Publish(b.resultTopic(), 1, false, payload)
	// A refused or skipped command changes nothing, so re-publish the unit's
	// real state: HA's controls snap back to what the thermostat is doing.
	if strings.HasPrefix(outcome, "refused") || strings.HasPrefix(outcome, "skipped") {
		b.PublishState()
	}
}

// ---- temperature (debounced) ----------------------------------------------

func (b *Bridge) onTempCmd(_ mqtt.Client, m mqtt.Message) {
	raw := strings.TrimSpace(string(m.Payload()))
	log.Printf("received temperature command raw=%q", raw)
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		b.result("temperature", raw, "rejected: not a number")
		return
	}
	b.queueTemp(int(f + 0.5))
}

// queueTemp coalesces rapid changes: only the last value within the debounce
// window is sent.
func (b *Bridge) queueTemp(t int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pendingTemp = t
	if b.tempTimer != nil {
		b.tempTimer.Stop()
	}
	b.tempTimer = time.AfterFunc(b.cfg.Debounce, b.applyTemp)
}

func (b *Bridge) applyTemp() {
	b.mu.Lock()
	req := b.pendingTemp
	b.mu.Unlock()
	reqS := strconv.Itoa(req)

	s := b.refresh()
	if err := checkReady(s); err != nil {
		b.result("temperature", reqS, "refused: "+err.Error())
		return
	}
	target, send, why := planTemp(s, req)
	if !send {
		b.result("temperature", reqS, "skipped: "+why)
		return
	}
	log.Print(why)
	if err := b.ctrl.SendTemperature(target); err != nil {
		b.result("temperature", reqS, "FAILED: "+err.Error())
		return
	}
	mode := s.Mode
	b.setOptimistic(optimistic{temp: target, tempMode: mode})
	b.verify("temperature", strconv.Itoa(target), func(n State) bool {
		return n.Mode == mode && n.Setpoint == target
	})
}

// ---- mode ------------------------------------------------------------------

func (b *Bridge) onModeCmd(_ mqtt.Client, m mqtt.Message) {
	mode := strings.TrimSpace(string(m.Payload()))
	log.Printf("received mode command raw=%q", mode)

	s := b.refresh()
	if err := checkReady(s); err != nil {
		b.result("mode", mode, "refused: "+err.Error())
		return
	}
	b.mu.Lock()
	last := b.lastSP
	b.mu.Unlock()
	if last <= 0 {
		last = s.Setpoint
	}
	kind, sp, why := planModeCmd(s, mode, last)
	if kind == cmdNone {
		b.result("mode", mode, "skipped: "+why)
		return
	}
	if kind != cmdMode {
		go b.applyPower(kind, mode, sp, why)
		return
	}
	if ok, wait := b.modeLimit.Take(); !ok {
		b.result("mode", mode, fmt.Sprintf("refused: last mode change was too recent (wait %s)", wait.Round(time.Second)))
		return
	}
	log.Print(why)
	if err := b.ctrl.SendMode(mode); err != nil {
		b.result("mode", mode, "FAILED: "+err.Error())
		return
	}
	b.setOptimistic(optimistic{mode: mode})
	b.verify("mode", mode, func(n State) bool { return n.Mode == mode })
}

// applyPower turns the unit off, or on in heat, with the touchscreen's own
// power messages. The screen sometimes ignores the first injected change after
// a touchscreen press, so the command is repeated until the unit shows it
// (up to 3 sends). HA shows the requested state meanwhile.
func (b *Bridge) applyPower(kind, mode string, sp int, why string) {
	b.powerMu.Lock()
	defer b.powerMu.Unlock()
	const attempts = 3
	log.Print(why)
	if b.cfg.DryRun {
		b.result("mode", mode, "dry-run: nothing was sent")
		return
	}
	want := "heat"
	o := optimistic{mode: "heat", tempMode: "heat", temp: sp}
	send := func() error { return b.ctrl.SendPower(true, "heat", sp) }
	if kind == cmdPowerOff {
		want = "off"
		o = optimistic{mode: "off"}
		send = func() error { return b.ctrl.SendPower(false, "", 0) }
	}
	o.hold = time.Duration(attempts)*b.cfg.VerifyWait + 5*time.Second
	b.setOptimistic(o)
	start := time.Now()
	n, err := confirmWithResend(attempts, b.cfg.VerifyWait, 250*time.Millisecond, send,
		func() bool { return b.refresh().Mode == want })
	b.clearOptimistic()
	b.PublishState() // HA now shows what the unit really reports
	switch {
	case err == nil:
		b.result("mode", mode, fmt.Sprintf("CONFIRMED by the unit after %s (%d send(s))", time.Since(start).Round(10*time.Millisecond), n))
	case errors.Is(err, errNotConfirmed):
		b.result("mode", mode, fmt.Sprintf("NOT CONFIRMED after %d sends over %s: the unit did not report the change", n, time.Since(start).Round(time.Second)))
	default:
		b.result("mode", mode, "FAILED: "+err.Error())
	}
}

// ---- verification ----------------------------------------------------------

// verify polls the unit after a command and reports whether it took effect.
// It checks every 250 ms and publishes the new state the moment the unit
// reports it, so HA sees the change quickly. In dry-run nothing was sent, so
// there is nothing to verify.
func (b *Bridge) verify(kind, requested string, applied func(State) bool) {
	if b.cfg.DryRun {
		b.result(kind, requested, "dry-run: nothing was sent")
		return
	}
	start := time.Now()
	deadline := start.Add(b.cfg.VerifyWait)
	for time.Now().Before(deadline) {
		time.Sleep(250 * time.Millisecond)
		if applied(b.refresh()) {
			b.clearOptimistic()
			b.PublishState()
			b.result(kind, requested, fmt.Sprintf("CONFIRMED by the unit after %s", time.Since(start).Round(10*time.Millisecond)))
			return
		}
	}
	b.clearOptimistic()
	b.PublishState() // put HA back in step with whatever the unit really did
	b.result(kind, requested, fmt.Sprintf("NOT CONFIRMED after %s: the unit did not report the change", b.cfg.VerifyWait))
}

func (b *Bridge) Close() {
	if b.cli != nil && b.cli.IsConnected() {
		b.cli.Publish(b.availTopic(), 1, true, "offline").Wait()
		b.cli.Disconnect(500)
	}
}

// discoveryPayload builds the HA MQTT-discovery config for a climate entity.
// Templates pull fields out of the single retained state JSON.
func (b *Bridge) discoveryPayload() []byte {
	st := b.stateTopic()
	cfg := map[string]any{
		"name":             b.cfg.DeviceName,
		"unique_id":        b.cfg.DeviceID,
		"object_id":        b.cfg.DeviceID,
		"modes":            []string{"off", "heat", "cool", "auto"},
		"temperature_unit": "F",
		"min_temp":         minTempF,
		"max_temp":         maxTempF,
		"temp_step":        1,
		"precision":        1.0,

		"current_temperature_topic":    st,
		"current_temperature_template": "{{ value_json.current_temp }}",
		"current_humidity_topic":       st,
		"current_humidity_template":    "{{ value_json.humidity }}",
		"temperature_state_topic":      st,
		"temperature_state_template":   "{{ value_json.setpoint }}",
		"mode_state_topic":             st,
		"mode_state_template":          "{{ value_json.mode }}",
		"action_topic":                 st,
		"action_template":              "{{ value_json.action }}",

		"temperature_command_topic": b.cmdTemp(),
		"mode_command_topic":        b.cmdMode(),

		"availability_topic":    b.availTopic(),
		"payload_available":     "online",
		"payload_not_available": "offline",

		"device": map[string]any{
			"identifiers":  []string{b.cfg.DeviceID},
			"name":         b.cfg.DeviceName,
			"model":        "M-Station MTL04-1",
			"manufacturer": "Midea",
		},
	}
	out, _ := json.Marshal(cfg)
	return out
}

// rawDiscoveryPayload: a diagnostic-free temperature sensor on the same device,
// fed by the unit's raw (0.1 F) sensor reading.
func (b *Bridge) rawDiscoveryPayload() []byte {
	cfg := map[string]any{
		"name":                        "Upstairs_Temp_Raw",
		"unique_id":                   b.cfg.DeviceID + "_temp_raw",
		"object_id":                   "upstairs_temp_raw",
		"state_topic":                 b.rawTopic(),
		"device_class":                "temperature",
		"state_class":                 "measurement",
		"unit_of_measurement":         "\u00b0F",
		"suggested_display_precision": 1,
		"availability_topic":          b.availTopic(),
		"payload_available":           "online",
		"payload_not_available":       "offline",
		"device": map[string]any{
			"identifiers": []string{b.cfg.DeviceID},
		},
	}
	out, _ := json.Marshal(cfg)
	return out
}
