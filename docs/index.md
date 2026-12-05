# Taking a Midea M-Station thermostat off the cloud

How I connected a **Midea M-Station smart thermostat (MTL04-1)** directly to Home Assistant over local MQTT, with the manufacturer's cloud no longer involved.

> **Work in progress.** This is a running log of an unfinished project, not a finished guide. It works on my one unit, one firmware, one house, and there are open questions listed below. It is not an official or supported method, and the control frames come from a third-party reverse-engineering project plus my own captures. This writes commands into a live HVAC controller: try it only on a unit you own, stand at the thermostat for the first tests, and expect to adapt it. No warranty, and things here may be wrong or change.

## The problem

The stock path from this thermostat to Home Assistant was four cloud hops:

```
Thermostat -> Midea cloud -> Google Home -> Starling hub -> Home Assistant
```

It was slow, it needed internet, and almost all of the thermostat's state was thrown away on the way (no humidity, no compressor state, no limits). I wanted one local hop:

```
Heat pump --UART--> Thermostat --> bridge agent --LAN--> MQTT --> Home Assistant
```

The rule I set: **the thermostat stays the brain.** It keeps doing all heat-pump communication, scheduling and fan control. Home Assistant only reads state and sets the target temperature and heat/cool mode.

## What the thermostat turned out to be

- A small Linux box (TinaLinux, an OpenWrt derivative, ARMv7) with Wi-Fi, a touchscreen and a serial link to the heat pump.
- It exposes **ADB over the network** (port 5555), unauthenticated. That is a security hole worth knowing about, and it is also how I got in. Keep such a device on a trusted network and block its internet access.
- Vendor daemons run on it: one talks to the cloud, one drives the UI, one bridges the serial port to the heat pump, and a watchdog keeps them alive.
- The UI daemon writes a verbose debug log to `/tmp/.lastlog`. It contains the displayed temperature, humidity, mode, setpoints, compressor and fan state, and the unit's limits. That log is the read path.

## Step 1: read the state

I wrote a small Go program (static ARM binary, no dependencies on the unit) that:

1. scrapes the debug log every 2 seconds,
2. decodes the fields (current temperature, mode, setpoint, action, humidity, compressor, fan running, limits, Wi-Fi signal),
3. publishes them as one retained JSON message to an MQTT broker, and
4. publishes a Home Assistant **MQTT discovery** config, so a native `climate` entity appears with no YAML.

Details worth knowing:

- Displayed temperature is the raw sensor value divided by 100.
- Mode values in the UI log: auto = 0, heat = 1, cool = 2, off = 4 (all confirmed by pressing each on the touchscreen and in the app). Off is really a power flag; the unit keeps its mode.
- `fan_state` means "fan running", not a speed, so I publish it read-only.
- The log's own timestamps and the system log's timestamps differ by a few seconds, and the log is cleared at boot.
- I only publish to MQTT when something Home Assistant can see actually changes (plus a 60 s heartbeat). Publishing on every sensor wobble made the thermostat card flicker.

## Step 2: run it as a service

The unit has a persistent `/data` partition and a procd init system. I put the binary and its config in `/data/midea-bridge/`, installed an init script, and linked it into `/etc/rc.d`. It starts at boot and respawns if it crashes. The MQTT login lives in a root-only file and reaches the program as environment variables, so it never shows up in the process list.

Busybox here has no `nohup` or `setsid`, which is why a plain background launch died when ADB disconnected. procd fixed that properly.

## Step 3: control, carefully

The touchscreen and the cloud agent both send commands to the serial bridge through a **System V message queue**. The bridge program writes into the same queue:

- Message type 1, an event code, a length, then the raw frame.
- A **29-byte frame** sets the temperature (one byte holds degrees F x 2 + 50).
- A **47-byte frame** switches between heat and cool.
- Frame templates come from the open-source project [jeffmcfadden/midea-thermostat](https://github.com/jeffmcfadden/midea-thermostat), and I confirmed the behavior against the vendor's own log lines on the unit.

I enabled control in stages. First a dry-run mode that only logged what it would send, then a +1 degree test while standing at the unit, then a heat/cool switch. After each command the bridge reads the state back and reports CONFIRMED or NOT CONFIRMED.

Safeguards, all unit-tested:

| Guard | What it does |
| --- | --- |
| Fresh state | Refuses to act if the vendor log has not been written in 30 s |
| Mode sanity | Temperature commands only in heat or cool |
| Limits | Clamps to 60-86 F intersected with the unit's own limits |
| No-ops | Skips a command equal to the current value, then re-syncs Home Assistant |
| Debounce | One frame, 0.4 s after the last slider move |
| Only what was captured | Heat/cool frames, power-off, and power-on into heat. Cool/auto from Off and Auto are refused: no message captured |

I originally added a one-minute lockout between mode changes. In real use it locked me out with no explanation, so it is **off by default** now. Manual control should never feel broken.

### Off and on

Off is not a mode frame. The touchscreen sends a small key/value message into the same queue (tag 0, then 8-byte key/value entries; setpoints as float32). I captured them by freezing the control daemon for 25 seconds with `SIGSTOP`, pressing the button, draining the queue with `msgrcv`, putting the messages back and unfreezing (`cmd/qpeek`). Power off is one entry, key 0 = 0. Power on into heat is six entries ending with the setpoint. Both are byte-for-byte tests in the repo.

One quirk: after a touchscreen press, the screen sometimes ignores the first injected change, and a repeat is accepted even when the control daemon already has the new state. So the bridge sends, waits for the screen's own log to show the change, and resends (up to 3 sends) if it does not. Home Assistant shows the requested state meanwhile.

## Problems along the way

- **The +/- buttons bounced** (pressing + went up, snapped back, then settled). The cause was Home Assistant's card resetting its pending press whenever the entity updated, and the bridge was updating on tiny humidity and sensor changes. Fix: publish only on visible changes, round humidity to whole percent, and show the new value immediately after a command (an "optimistic" overlay) until the unit confirms.
- **Cloud commands still arrive** while the thermostat has internet, from Google Home and the vendor app. They use a different path, and they also move the setpoint. Cutting the internet removes them.
- **The unit has one shared setpoint** across heat and cool, and a compressor restart delay of about three minutes after switching mode. That is the unit's own protection, not a bridge bug.

## Step 4: cut the cloud

I blocked the thermostat's **internet** on the router, not on the device, and left its local network access alone. ADB, MQTT and the bridge keep working. Reserve the unit's IP address in the router first so the rule keeps matching.

## What is not covered, and what we are still figuring out

- **Auto**, and turning on into **cool**: no captured message.
- **Fan**: the thermostat handles it, by design.
- **Dry mode (dehumidify):** the app has a timed dehumidify session (15/30/45/60 min, cool or auto only, off below 65 F). The log shows its state (`smart_dehum_open`, `dehum_interval`, `dehum_time_left`) but I have not captured a start command.
- **Schedules:** I used Home Assistant for scheduling and left the unit's own schedule off.

## Extras

- A second entity publishes the thermostat's raw sensor reading at 0.1 F resolution, since the displayed temperature moves in whole degrees.
- Apple Home shows the unit as a plain thermostat tile; HA adds a separate fan service only for entities that report fan modes.

## Reproducing this (at your own risk)

These steps are what worked for me so far. They are not a tested, polished procedure.

You need: the thermostat on your network, an MQTT broker (Mosquitto works), Home Assistant with the MQTT integration, Go to build, and Android platform tools for ADB.

1. Build the static ARM binary (`GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0`).
2. Deploy in dry-run first and confirm the entity matches the screen.
3. Reboot the thermostat and confirm the service comes back.
4. Enable control while standing at the unit and test small changes.
5. Block the unit's internet at the router.

The code, tests and deploy scripts are in this repository.

## Still open

- Auto, and power-on into cool: no captured messages yet.
- Why the screen sometimes ignores the first injected power change after a touchscreen press (the resend works around it).
- How to start and stop dry mode from Home Assistant (needs a captured command, and warm weather to test).
- What the supported-modes bitmask in the log (`available_mode`) encodes.
- How often the unit itself refreshes its raw temperature reading.
- Long-term stability: it has only been running for days, and I have not tested firmware updates (which is one reason to block the unit's internet).
- Other units and firmware versions: untested.

Findings here may be corrected as I learn more.

## Credits

Frame formats from [jeffmcfadden/midea-thermostat](https://github.com/jeffmcfadden/midea-thermostat). Everything else was worked out by reading the unit's own logs.
