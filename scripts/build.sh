#!/bin/sh
# Cross-compile the bridge for the M-Station (ARMv7 / TinaLinux).
# Produces a static, dependency-free binary.
set -e
cd "$(dirname "$0")/.."
GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 \
  go build -trimpath -ldflags="-s -w" -o midea-thermostat-bridge .
echo "built: $(pwd)/midea-thermostat-bridge"
file midea-thermostat-bridge
