#!/bin/sh
# Deploy the bridge to the thermostat over ADB and install it as a boot service.
#
# SAFE BY DEFAULT: runs with --dry-run, so control frames are NEVER sent until
# you re-run with CONTROL=1 (do that standing at the unit).
#
# Usage:
#   ./deploy.sh <thermostat-ip> <mqtt-broker-url> [mqtt-user] [mqtt-pass]
#   CONTROL=1 ./deploy.sh <thermostat-ip> <mqtt-broker-url> [user] [pass]
#
# Settings go to /data/midea-bridge/bridge.args; the MQTT login goes to
# /data/midea-bridge/bridge.env (both mode 600, root) and reaches the bridge as
# environment variables, so the password never appears in the process list.
# Passwords must not contain single quotes.
set -e

IP="${1:?thermostat IP required}"
BROKER="${2:?mqtt broker url required, e.g. tcp://192.168.1.10:1883}"
MUSER="${3:-}"
MPASS="${4:-}"

ADB="${ADB:-adb}"
DEV="$IP:5555"
REMOTE_DIR=/data/midea-bridge
BIN="$(dirname "$0")/../midea-thermostat-bridge"
INITD="$(dirname "$0")/midea-bridge.initd"

[ -f "$BIN" ] || { echo "binary not found; run scripts/build.sh first" >&2; exit 1; }
[ -f "$INITD" ] || { echo "$INITD not found" >&2; exit 1; }

ARGS="-broker $BROKER -interval 2s"
if [ "${CONTROL:-0}" = "1" ]; then
  echo "!! CONTROL ENABLED: HA will be able to send setpoint/mode frames."
else
  ARGS="$ARGS -dry-run"
  echo ".. dry-run: commands from HA are logged but NOT sent (safe)."
fi

echo ">> connecting to $DEV"
"$ADB" connect "$DEV" >/dev/null

echo ">> stopping any running instance"
"$ADB" -s "$DEV" shell "[ -x /etc/init.d/midea-bridge ] && /etc/init.d/midea-bridge stop; kill \$(pidof midea-thermostat-bridge) 2>/dev/null; true"

echo ">> pushing binary + service script"
"$ADB" -s "$DEV" shell "mkdir -p $REMOTE_DIR"
"$ADB" -s "$DEV" push "$BIN" "$REMOTE_DIR/midea-thermostat-bridge" >/dev/null
"$ADB" -s "$DEV" shell "chmod +x $REMOTE_DIR/midea-thermostat-bridge"
"$ADB" -s "$DEV" push "$INITD" /etc/init.d/midea-bridge >/dev/null
"$ADB" -s "$DEV" shell "chmod +x /etc/init.d/midea-bridge"

echo ">> writing config ($REMOTE_DIR/bridge.args, root-only)"
"$ADB" -s "$DEV" shell "umask 077; printf '%s\n' '$ARGS' > $REMOTE_DIR/bridge.args; chmod 600 $REMOTE_DIR/bridge.args"

echo ">> writing credentials ($REMOTE_DIR/bridge.env, root-only)"
TMPENV="$(mktemp)"
printf "MQTT_USER='%s'\nMQTT_PASS='%s'\n" "$MUSER" "$MPASS" > "$TMPENV"
"$ADB" -s "$DEV" push "$TMPENV" "$REMOTE_DIR/bridge.env" >/dev/null
rm -f "$TMPENV"
"$ADB" -s "$DEV" shell "chmod 600 $REMOTE_DIR/bridge.env"

echo ">> enabling at boot"
"$ADB" -s "$DEV" shell "ln -sf ../init.d/midea-bridge /etc/rc.d/S99midea-bridge"

echo ">> starting service"
"$ADB" -s "$DEV" shell "/etc/init.d/midea-bridge start" || true
sleep 4

if "$ADB" -s "$DEV" shell "pidof midea-thermostat-bridge" | grep -q '[0-9]'; then
  echo ">> running under procd."
else
  echo "!! service did not start; falling back to a direct launch (NOT persistent)"
  "$ADB" -s "$DEV" shell \
    "cd $REMOTE_DIR && . ./bridge.env && export MQTT_USER MQTT_PASS && (trap '' HUP; exec ./midea-thermostat-bridge \$(cat bridge.args) \
     >/tmp/midea-bridge.log 2>&1 </dev/null) & sleep 1"
  sleep 3
fi

echo ">> recent bridge log:"
"$ADB" -s "$DEV" shell "logread 2>/dev/null | grep mstation | tail -n 8; tail -n 8 /tmp/midea-bridge.log 2>/dev/null" || true
echo ">> done. Entity should be live in Home Assistant."
