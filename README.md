# midea-thermostat-bridge

> **Work in progress, unofficial.** Tested on one unit only; some parts are still being figured out. Writes commands to a live HVAC controller. Use at your own risk (MIT licensed, no warranty). Full write-up: [docs/index.md](docs/index.md).

Local Home Assistant control for a **Midea M-Station smart thermostat (MTL04-1)**,
with **no cloud**. A tiny static agent runs *on* the thermostat, reads its live
state, publishes to MQTT with Home Assistant auto-discovery, and (optionally)
relays setpoint/mode commands from HA back to the unit.

The thermostat stays the brain. It keeps doing all heat-pump comms, scheduling,
and **fan control**. This bridge only reads state and relays setpoint/mode. Fan
is never driven from HA — it's published read-only.

```
Heat pump ──UART──► M-Station thermostat ──► bridge agent ──LAN──► MQTT ──► Home Assistant
                     (keeps running everything)      (this project)   (local only)
```

## Why this exists

The stock path is NetHomePlus → Midea cloud → Google Home → Starling → HA (four
cloud hops, almost all state thrown away). This replaces all of it with one
local hop. Cut the thermostat's **internet** (not its LAN) and nothing here
breaks — MQTT is local — while the Midea cloud and OTA updates are severed.

## How it works

- **Read:** scrapes the vendor debug log (`/tmp/.lastlog`, `/tmp/.lastlog.old`)
  for `page_ui_refresh_background`, `f_temp`/`humi_val`, and the UI-state line.
  Publishes one retained JSON state message.
- **Discovery:** publishes an HA MQTT-discovery config so a native `climate`
  entity appears automatically — no YAML, no custom component.
- **Control:** injects frames into `dev_app`'s SysV message queue
  (`ftok("/tmp/dev_msg",1)`, event `0x30000`, 29-byte temp frame, 47-byte mode
  frame) — the same mechanism the touchscreen and app use. Frame templates and
  message layout are from [jeffmcfadden/midea-thermostat](https://github.com/jeffmcfadden/midea-thermostat),
  corroborated by on-device analysis.

Control uses the ARM direct `msgget`/`msgsnd` syscalls, with a fallback to the
multiplexed `ipc()` syscall if the kernel returns ENOSYS.

## Project layout

| File | Purpose |
| --- | --- |
| `main.go` | flags, run loop |
| `parser.go` | log → `State` decoding |
| `frames.go` | pure control-frame + message construction (tested) |
| `control.go` | SysV queue injection (linux/arm only) |
| `control_stub.go` | host build/test stub |
| `mqtt.go` | MQTT connect, discovery, publish, command handlers |
| `*_test.go` | native unit tests (parser + frame bytes) |
| `scripts/build.sh` | cross-compile ARMv7 |
| `scripts/deploy.sh` | push + run over ADB (safe/dry-run by default) |
| `scripts/S99midea-bridge` | reboot-persistence hook (verify on-device) |

## Build & test

```sh
go test ./...        # native unit tests
scripts/build.sh     # -> ./midea-thermostat-bridge (ARMv7 static)
```

## Deploy — phased (matches the project plan)

Everything through Phase 3 is **read-only and safe**. Phase 4 (control) is the
only step with real-world risk and should be done with you physically at the unit.

### Phase 2 — read path (safe)
With your thermostat on the network and your MQTT broker IP known:
```sh
scripts/deploy.sh <thermostat-ip> tcp://<broker-ip>:1883 [user] [pass]
```
This pushes to `/data/midea-bridge`, runs in **dry-run** (commands logged, never
sent), and the `climate` entity should appear in HA. Verify it tracks the unit:
```sh
adb -s <thermostat-ip>:5555 shell "/data/midea-bridge/midea-thermostat-bridge -once"
```
prints the decoded state as JSON — compare to the physical screen.

### Phase 3 — persistence + cut the cloud
- Edit `scripts/S99midea-bridge` (broker, auth), install it, and **reboot-test**.
- Add a firewall/VLAN rule that blocks the thermostat's **internet** but keeps
  LAN. Confirm the entity stays live and the Midea cloud is gone.

### Phase 4 — enable control (do this at the unit)
Only after read-only is confirmed:
```sh
CONTROL=1 scripts/deploy.sh <thermostat-ip> tcp://<broker-ip>:1883 [user] [pass]
```
Change the HA setpoint and watch the wall unit + heat pump follow. Start with a
small 1°F change while standing at the thermostat.

## Home Assistant setup (one-time)

1. Run an MQTT broker (the Mosquitto add-on, or a Mosquitto container if you run HA in Docker).
2. **Settings → Devices & Services** — accept the auto-offered **MQTT** integration.
3. Deploy the bridge. The **Midea M-Station** climate entity appears on its own.

Broker URL in deploy is `tcp://<HA-ip>:1883`. If you set Mosquitto credentials,
pass them as the user/pass args.

## Control safeguards

Every command from HA passes through these checks (`guard.go`, unit-tested)
before a frame is injected:

| Guard | Behavior |
| --- | --- |
| Fresh state | Refuses if the vendor log hasn't been written in 30 s or no state has been read |
| Mode sanity | Temperature commands are refused unless the unit is in heat or cool |
| Unit limits | Setpoints are clamped to 60-86 F intersected with the unit's own `cooling_min`/`heating_max` |
| No-ops | A command equal to the current setpoint/mode is skipped; HA is re-synced to the unit's real state after any skipped or refused command |
| Debounce | A dragged slider sends one frame, `-debounce` (0.4 s) after the last change |
| Mode rate limit | Off by default so manual control is never locked out; set `-mode-gap 60s` to enforce a minimum time between mode changes |
| Only heat/cool | `off`/`auto` are never sent (no captured frame) |
| Readback | After a send, the unit's state is polled every 250 ms for up to `-verify-wait` (25 s), and published as soon as it changes and the result is logged and published to `midea/thermostat/command_result` (CONFIRMED / NOT CONFIRMED) |

The MQTT login is stored in `/data/midea-bridge/bridge.env` (mode 600) and passed
as environment variables, so it never appears in the process list.

Bridge log: `logread | grep mstation` on the thermostat.

## Verify-on-device (honest TODOs)

Confirmed from captures: `mode=1`→heat, `fan_state=0`→auto, temp = `sensor_temp/100`,
heat setpoint, humidity, limits, 72°F→`0xC2`. **Not yet confirmed** (sensible
defaults in `parser.go`, change if they differ):

- Mode values other than heat (`cool=2`, `off=0`, `auto=3` are assumed).
- `fan_state` looks like "fan running" (1) vs idle (0), not a speed; published as `fan_running`.
- `off`/`auto` have **no capture**, so they are rejected on the control path (we
  never send an unknown frame). Setpoint and heat/cool are fully supported.
- The control frames have **no checksum** in the reference; they worked as fixed
  captures. Confirm your unit accepts them (Phase 4).
- UART on this unit is `/dev/ttyS3` (reference used `ttyS2`); irrelevant to the
  log/queue approach but noted.

## Safety

- ADB is open and unauthenticated on this device — keep it on a trusted/isolated
  VLAN and block its internet so no OTA closes the hole or changes the log format.
- The bridge binds nothing; it only connects out to your broker.
- Control writes go to the live HVAC path. Keep `--dry-run` until you've verified
  read-only, then enable control deliberately.
