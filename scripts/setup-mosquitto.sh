#!/bin/sh
# Set up a LAN-only Mosquitto broker in Docker on the machine that will host the broker.
# Run this ON the broker host (needs docker; asks for sudo once to fix file ownership).
#
#   scp scripts/setup-mosquitto.sh user@broker-host:~/ && ssh -t user@broker-host sh ./setup-mosquitto.sh
#
# Creates two MQTT users (you choose the passwords at the prompts):
#   thermostat     - used by the bridge on the M-Station
#   homeassistant  - used by Home Assistant's MQTT integration
set -e

DIR="$HOME/mosquitto"
IMG="eclipse-mosquitto:2"

command -v docker >/dev/null || { echo "docker not found" >&2; exit 1; }

# Use sudo for docker if this user isn't in the docker group.
DOCKER=docker
if ! docker info >/dev/null 2>&1; then
  echo "Plain docker was denied; using sudo docker (you may be asked for your sudo password)."
  DOCKER="sudo docker"
fi

mkdir -p "$DIR/config" "$DIR/data" "$DIR/log"

cat > "$DIR/config/mosquitto.conf" <<'EOF'
listener 1883
persistence true
persistence_location /mosquitto/data/
allow_anonymous false
password_file /mosquitto/config/passwd
EOF

: > "$DIR/config/passwd"

ask() { # ask <user>  -> sets PW
  printf "Choose a password for MQTT user '%s': " "$1"
  stty -echo; read -r PW; stty echo; printf "\n"
  [ -n "$PW" ] || { echo "empty password" >&2; exit 1; }
}

ask thermostat
$DOCKER run --rm --user root -v "$DIR/config:/mosquitto/config" "$IMG" \
  mosquitto_passwd -b -c /mosquitto/config/passwd thermostat "$PW"
ask homeassistant
$DOCKER run --rm --user root -v "$DIR/config:/mosquitto/config" "$IMG" \
  mosquitto_passwd -b /mosquitto/config/passwd homeassistant "$PW"
PW=""

# The container runs as uid 1883; give it the files.
sudo chown -R 1883:1883 "$DIR"
sudo chmod 0700 "$DIR/config/passwd"

$DOCKER rm -f mosquitto >/dev/null 2>&1 || true
$DOCKER run -d --name mosquitto --restart unless-stopped \
  -p 1883:1883 \
  -v "$DIR/config:/mosquitto/config" \
  -v "$DIR/data:/mosquitto/data" \
  -v "$DIR/log:/mosquitto/log" \
  "$IMG"

sleep 2
$DOCKER logs --tail 5 mosquitto
echo
echo "Broker is up on port 1883. LAN IP(s) of this host:"
hostname -I 2>/dev/null || ip -4 addr show | grep inet
echo "Do NOT forward port 1883 on your router."
