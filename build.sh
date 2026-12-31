#!/bin/sh
# Builds the Windows exe (needs only Go and python3). Tests: CHAOS=1 mock/test.sh
set -e
cd "$(dirname "$0")"; D=${1:-dist}; mkdir -p "$D"
python3 tools/make_icon_syso.py
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-H windowsgui -s -w" -o "$D/Spotify Transfer.exe" .
