# Midea M-Station thermostat bridge: handoff

As of 2026-12-06. Everything an engineer or AI agent needs to continue without the original chat.
Read this first, then `README.md` and `docs/index.md` (the public-style write-up), then the code.

The repo is private (GitHub: QuesadillaZilla/midea-thermostat-bridge). Commit identity is the GitHub noreply
address. Push only when the owner asks.

---

## 1. Goal and principles

Connect the owner's **Midea M-Station MTL04-1** thermostat (ducted heat pump, entity name "Upstairs") directly
to Home Assistant over **local MQTT**, with the manufacturer's cloud out of the loop.

```
Heat pump --UART--> Thermostat (runs our Go bridge) --LAN--> Mosquitto --> Home Assistant --> HomeKit
```

1. **The thermostat stays the brain.** It keeps doing all heat-pump communication, scheduling and fan control.
   HA reads state, sets the setpoint, and sets off / heat / cool.
2. **Manual control must never feel broken.** No unexplained lockouts (the early 60 s mode lockout was removed;
   `-mode-gap` defaults to 0).
3. **Nothing is sent that was not captured from the unit itself** (or from the third-party frame templates and
   then confirmed against the unit's logs). No guessing message layouts.
4. **Test first, and stand at the unit** for any new kind of command.

Environment: thermostat `192.168.1.225`, MQTT broker `192.168.1.172:1883`, MQTT user `thermostat`. The password
is stored only in `/data/midea-bridge/bridge.env` on the unit (root-only) and is not written in this repo. It is a
password the owner also uses elsewhere (see section 10).

---

## 2. The device

- Linux box (TinaLinux, an OpenWrt derivative, ARMv7), Wi-Fi, touchscreen, UART to the heat pump.
- **ADB over the network, port 5555, no authentication.** That is how we get in. Run
  `adb connect 192.168.1.225:5555`. On the Mac, adb is Homebrew's (`/opt/homebrew/bin`).
- Busybox: no `nohup`/`setsid`. Use procd (see section 6) for anything that must outlive an ADB session.
- Persistent storage is `/data`. `/tmp` is RAM.

### 2.1 Processes (pids change on reboot)

| Process | Role |
| --- | --- |
| `dev_app 1` (was pid 1681) | Talks UART to the heat pump. Owns state. Reads **SysV queue 2**. |
| `meiju 0` (1684) | The touchscreen UI. Writes the debug log. Sends UI commands to queue 2. |
| `msmart 0` (1682) | Cloud agent (Midea cloud, `35.71.136.152:28443`). Also sends into queue 2. |
| `watchdogd` / `deamon` | Watchdog; restarts vendor daemons that look hung. Keep any freeze of a daemon to seconds. |
| our bridge | `/data/midea-bridge/midea-thermostat-bridge`, a procd service. |

### 2.2 System V message queues (`cat /proc/sysvipc/msg`)

| Queue | Key | Direction (observed) |
| --- | --- | --- |
| 2 | 17895884 = `ftok("/tmp/dev_msg", 1)` | meiju / msmart / our bridge **to dev_app**. This is the control queue. |
| 4 | 17895890 | dev_app **to meiju** (state pushes to the screen) |
| 5 | 17892130 | dev_app to msmart |
| 6 | 17892182 | msmart outbound; 20 messages sit unread there, ignore |

All messages are `mtype = 1` with a 1056-byte zero-padded `mtext`.

### 2.3 The log (our read path)

`/tmp/.lastlog` (and `.lastlog.old` after rotation; **read both**, the log is also cleared at boot). Useful lines:

- `meiju: [page_ui_refresh_background] mode=M, auto_state=A, fan_state=F, sensor_temp=T, heatTemperValue=H, coolTemperValue=C, compressor_state=K`
  This is what the bridge parses. It is periodic and **lags a command by up to about 15 s**.
- `dev_app: ... RAC_DEV_AHU3_STATE, power: N, mode: M, ... temp_set: X` (dev_app's own state, reacts at once).
  Mode numbering here differs (auto 1, cool 2, heat 4).
- `dev_app: rac_dev_kv_parse ... key K, i_val V, f_val F` (what dev_app parsed from a key/value command).
- `get_dev_sensor_data ... sensor->f_temp = 71.48 sensor->humi_val = 48.1` (raw 0.1 F sensor and humidity).
- Limits: `heating_max=86 cooling_min=60`; dehumidify: `smart_dehum_open`, `dehum_interval`, `dehum_time_left`.

### 2.4 Decoded facts

- UI log `mode`: **auto = 0, heat = 1, cool = 2, off = 4**. All confirmed by pressing each on the touchscreen and in
  the Midea app. Off is really a power flag (the unit keeps its mode); the UI log shows mode=4 for it.
- `auto_state` is sticky and unreliable. Ignore it.
- `heatTemperValue` while off is sometimes 0 and sometimes the old value. Do not rely on it. The bridge remembers the
  last setpoint seen while on (`lastSP`).
- Displayed temperature = `sensor_temp / 100` (whole degrees). The raw sensor (`f_temp`) has 0.1 F resolution.
- `fan_state` means "fan running", not a speed.
- One shared setpoint across heat and cool. About 3 minutes compressor restart delay after a mode change (the unit's
  own protection).
- The app has a timed dehumidify session (15/30/45/60 min, cool or auto only, disabled below 65 F). Not controlled yet.

---

## 3. Control path: what we send

We write into queue 2 with `msgsnd` (raw syscalls, no cgo).
Two message families exist.

### 3.1 Frame messages (temperature, heat/cool)

`tag u32 = 1`, `event u32 = 0x30000`, `len u32` at `[8..11]`, the frame at `[12..]`.

- **29-byte frame** sets the setpoint (one byte = degrees F x 2 + 50).
- **47-byte frame** switches heat/cool.
- Templates come from [jeffmcfadden/midea-thermostat](https://github.com/jeffmcfadden/midea-thermostat); behavior
  confirmed against the unit's own log lines.

### 3.2 Key/value messages (power; what the touchscreen itself sends)

`tag u32 = 0`, `event u32 = 0`, entry count `u16` **big-endian** at `[8..9]`, 2 pad bytes, then 8-byte entries
(`key u32 LE, value u32 LE`; floats as float32 bits) starting at `[12..]`.

- **Power off:** `[(0,0)]`.
- **Power on into heat:** `[(0,1),(3,4),(25,0),(30,0),(1,float32(setpoint)),(31,0)]` (key 3 = 4 is dev_app's heat).
- Both are golden-tested byte-for-byte against captures (`frames_test.go`).
- **Not captured:** power-on into cool or auto. The value 2 for cool is a guess; do not use it until captured.

### 3.3 qpeek: how new messages were captured

Without kernel `MSG_COPY`, we cannot peek a queue. The technique (`cmd/qpeek`, `peek-run.sh` on the unit):

1. `kill -STOP` dev_app for a fixed window (25 s; a `trap` always sends `SIGCONT`).
2. The owner presses the touchscreen / app button; the message piles up in queue 2.
3. `qpeek -id 2` drains it with `msgrcv`, hex-dumps it, **re-sends every message in order**, then `SIGCONT`.

Use a fixed window. An "auto-trigger on lspid" approach fired at once (senders alternate) and captured nothing.
For the dev_app to UI queue, `/data/midea-bridge/ui-peek.sh <off|heat:N>` freezes meiju instead (keep it to a few
seconds), injects, reads queue 4 and restores. It showed queue 4 carries a state struct (tag 3, event 1; setpoint
as float32) plus tag 3 / event 0x25 notifications.

---

## 4. The screen quirk and its workaround

Seen repeatedly: after a **touchscreen press**, the first injected power change is often applied by dev_app (its
`power:` line flips at once) but **ignored by the screen**; the UI log and the display stay on the old mode, even
after 150 s. **Sending the same message again is accepted** (screen follows within about 6-15 s), even though dev_app
already had that state. It also happened once after an injected power-on. Root cause is unknown (the UI seems to drop
the state push that follows a local press; dev_app does not repeat it).

Workaround in the bridge (`confirmWithResend`, `applyPower`): send, wait up to `-verify-wait` (25 s) for the UI log to
show the change, resend if not, up to 3 sends. HA shows the requested state meanwhile (optimistic overlay held for
about 3 x verify-wait). Resending is idempotent for power on/off. Do not use it for non-idempotent commands.

Measured results (over MQTT, the same path HA uses): Off 10.7 s on one send; Off after a touchscreen Heat press 29.6 s
on two sends; Heat from Off 4.4 s on one send.

---

## 5. The bridge (Go, static ARM binary, no dependencies on the unit)

| File | Holds |
| --- | --- |
| `main.go` | Flags/config, service loop (poll every `-interval`, default 2 s). `-power off|heat:<F>` is a one-shot injector. |
| `parser.go` | Parses the log into `State`; `modeString`, `derive()` (setpoint/action), `HAKey()`, `PublishJSON()`. |
| `guard.go` | Pure safety logic: limits, `checkReady`, `planTemp`, `planMode`, **`planModeCmd`**, mode limiter, optimistic overlay, **`confirmWithResend`**. |
| `frames.go` | Frame and power-message builders. |
| `control.go` / `control_stub.go` | `SendTemperature`, `SendMode`, `SendPower`, `inject` (linux/arm real, other OS stub). |
| `mqtt.go` | HA discovery, topics, publish-on-change, command handlers, `applyPower`, `verify`. |
| `cmd/qpeek` | Queue drain/restore tool for the unit. |
| `scripts/deploy.sh`, `midea-bridge.initd`, `setup-mosquitto.sh` | Deployment. |
| `*_test.go` | Parser, guards, frames, power planning and resend. All pass (`go test ./...`). |

### 5.1 MQTT topics (base `midea/thermostat`)

`state` (retained JSON: current_temp, mode, action, setpoint, fan_running, compressor, humidity, heat_max, cool_min,
wifi_rssi, sensor_temp), `availability` (retained, will = offline), `set/temperature`, `set/mode`,
`command_result` (non-retained: command, requested, result, time), `sensor_temp_raw` (retained, 0.1 F). Discovery is
published retained on every (re)connect; the climate lists modes off/heat/cool/auto. A second entity
**Upstairs_Temp_Raw** (sensor, device class temperature, F) shows the raw reading.

### 5.2 Behavior

- **Publish only on a visible change** (mode, setpoint, action, whole degrees, whole-percent humidity) plus a 60 s
  heartbeat. Publishing every sensor wobble made HA's +/- presses bounce (the card resets pending presses).
- **Optimistic overlay:** after a command the requested value is published at once and held until the unit confirms
  (3 s for frame commands; longer for power).
- **Guards:** refuses if the log is older than 30 s; temperature only in heat/cool; clamps to 60-86 intersected with the
  unit's limits; skips no-ops (and re-syncs HA); 0.4 s debounce on temperature; no mode lockout by default.
- **`planModeCmd`:** `off` becomes power-off (skipped if already off). From Off: `heat` becomes power-on at the last
  on-setpoint (clamped; refused if none is known); cool/auto refused. While on: heat <-> cool frame as before; auto refused.
- **Temperature while off is refused** (we would not know which setpoint moves).
- MQTT client uses a clean session; no commands are queued on the broker, and no commands are retained on the topics.

---

## 6. Deployment

On the unit: `/data/midea-bridge/` holds `midea-thermostat-bridge` (the service), `bridge.args`, `bridge.env`
(root-only; MQTT login), `bridge-test` (a second build used for the `-power` one-shot), `qpeek`, `peek-run.sh`,
`ui-peek.sh`. The init script is `/etc/init.d/midea-bridge` (procd, respawn), linked into `/etc/rc.d`.

```bash
# 1. Build (the deploy script does NOT compile; it pushes whatever binary is in the repo root)
GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o midea-thermostat-bridge .
# 2. Deploy. Without CONTROL=1 it runs in dry-run (logs, sends nothing).
CONTROL=1 sh scripts/deploy.sh 192.168.1.225 tcp://192.168.1.172:1883 thermostat '<mqtt password>'
```

(`bridge-test` and `qpeek` were pushed by hand with `adb push`; they are not part of `deploy.sh`.)

The unit's syslog ring (`logread`) is tiny and noisy: the bridge's lines are often gone within a minute. To see a
command's outcome, subscribe to `midea/thermostat/command_result` (a small throwaway Go publisher/subscriber on the
bridge's MQTT library did this; it is not kept in the repo, so recreate it or add a proper tool).

---

## 7. Where we stand (2026-12-06)

**Working and deployed** (service runs the build from commit `6ac7014`, control enabled):
- Read path: mode, setpoint, action, room temperature, humidity, compressor, limits, Wi-Fi; raw sensor entity.
- Control: setpoint, heat/cool, **Off, and Heat from Off**, each confirmed against the unit; resend for the screen quirk.
- Apple Home shows the unit as a plain thermostat tile; the minisplits (ESP32) show "All On" because HA adds a fan
  service for climates with fan modes. The bridge does not publish fan modes on purpose.
- Repo: private on GitHub, `main` pushed through `6ac7014`. License MIT. The Pages site
  (`docs/`, jekyll-theme-minimal) may no longer be public now that the repo is private.
- Unit state at the end of the session: **Heat, setpoint 67**.

**Not done:**
- **Cloud cut-off.** The owner will block the thermostat's internet at the router (not on the device). After they say
  it is applied, verify: no connection to `35.71.136.152:28443` (check `netstat`/`/proc/net/tcp` on the unit), ADB
  still reachable, bridge connected and publishing, a +1 press works end to end, and the screen still behaves.
  Cloud commands (Google Home, the Midea app) also move the setpoint while online; cutting the internet ends that.
- **Auto, and power-on into cool:** no captured message. Capture with qpeek (pause dev_app, owner presses it on the
  touchscreen, hex-dump), add a golden test, then wire into `buildPowerMessage`/`planModeCmd`.
- **Dry mode (dehumidify):** the app starts timed sessions; no start/stop message captured. Needs warm weather to test.
- **Replayed commands from HA.** Within about 1 s of every bridge (re)connect, something in HA sends `mode=heat` and
  `temperature=67` (matching current state, so harmless today), and a duplicate `heat` arrived when Heat was sent
  manually. It is not the broker (nothing retained, clean session). Suspects: the Climate Scheduler integration
  (the owner's other project in `Clime-Scheduler-Fork`) re-applying its state when the entity becomes available, a
  HomeKit automation, or a script. **Now that Off works, a stale "off" from that source would power the unit off.**
  Identify the source before relying on schedules that include Off.
- Overnight/multi-day stability soak; behavior across a thermostat reboot with internet blocked (service should come
  back; confirmed earlier, re-confirm after the router change); firmware updates (blocking the internet prevents them).
- Root cause of the screen quirk (section 4).

**Related but separate (other repo, nothing changed):** the HA sensor "Midea M Station Rate" is the Climate Scheduler
integration's `RateSensor` (`custom_components/climate_scheduler/sensor.py`, `SAMPLE_SIZE=10`, unit `°C/h` hard-coded
around line 168), not part of this bridge. It labels a Fahrenheit climate in `°C/h` and uses a 10-sample window. Fix
only if the owner asks.

---

## 8. Rules for whoever continues

1. Any new kind of command: capture it from the unit first, write a golden test against the captured bytes, then wire it.
   Stand at the unit with the owner for the first live test, and tell them what will happen before it does.
2. Freezing a vendor daemon: fixed short window, a `trap` that always sends `SIGCONT`, never longer than needed
   (watchdogd supervises). dev_app 25 s was fine; meiju only for a few seconds.
3. Restoring the unit: always leave it in the state the owner expects (it was left in Heat 67), and say so.
4. Tests first: `go test ./...` and `GOOS=linux GOARCH=arm go vet ./...` before any deploy. Build before `deploy.sh`.
5. Do not push, deploy a new build, or change router/MQTT credentials without the owner's go-ahead.
6. Do not put the MQTT password or any personal email address in the repo or docs.
7. If HA shows something different from the screen, read dev_app's `RAC_DEV_AHU3_STATE, power:` line and the UI
   log together before blaming the bridge; the UI log lags and the screen can miss pushes.

---

## 9. Quick commands

```bash
adb connect 192.168.1.225:5555
adb -s 192.168.1.225:5555 shell 'cat /proc/sysvipc/msg'                       # queues
adb -s 192.168.1.225:5555 shell '(cat /tmp/.lastlog.old /tmp/.lastlog) | grep -E "page_ui_refresh_background|RAC_DEV_AHU3_STATE, power" | tail -4'
adb -s 192.168.1.225:5555 shell '/data/midea-bridge/bridge-test -power off'   # one-shot injects (also: heat:67)
adb -s 192.168.1.225:5555 shell '/data/midea-bridge/peek-run.sh 25'           # capture what the touchscreen sends
adb -s 192.168.1.225:5555 shell '/etc/init.d/midea-bridge restart'
```

---

## 10. Open decisions for the owner

- When to apply the router block (and confirm the unit's IP is reserved so the rule keeps matching).
- Whether to keep the shared MQTT password for the thermostat's login. Changing it needs a broker password
  reset and a redeploy (`deploy.sh` rewrites `bridge.env`).
- Whether to capture Auto and Cool power-on, and dry mode, or leave them out.
- Whether to make the repo public again (then re-check the docs for placeholders: IPs and the account name).
- The Go module path is still `github.com/Leotorrente42/midea-thermostat-bridge` (the GitHub account was renamed to
  QuesadillaZilla). Harmless for a binary, but update it if the repo is ever imported as a module.
