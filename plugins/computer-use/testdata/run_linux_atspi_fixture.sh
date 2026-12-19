#!/bin/sh
set -eu

if [ "${UNIMI_ATSPI_FIXTURE_SESSION:-}" != "1" ]; then
	UNIMI_ATSPI_FIXTURE_SESSION=1 exec dbus-run-session -- "$0"
fi

fixture_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
plugin_dir=$(CDPATH= cd -- "$fixture_dir/../.." && pwd)
display=:97

Xvfb "$display" -screen 0 1024x768x24 -nolisten tcp &
xvfb_pid=$!
DISPLAY="$display" GTK_MODULES=atk-bridge python3 "$fixture_dir/linux_atspi_fixture.py" &
fixture_pid=$!
cleanup() {
	kill "$fixture_pid" "$xvfb_pid" 2>/dev/null || true
	wait "$fixture_pid" "$xvfb_pid" 2>/dev/null || true
}
trap cleanup EXIT INT TERM

sleep 1
app_id=$(readlink -f "/proc/$fixture_pid/exe")
DISPLAY="$display" UNIMI_COMPUTER_USE_ATSPI_APP="$app_id" go test -C "$plugin_dir" ./computer-use -run '^TestLinuxATSPILiveGTKFixture$' -count=1
