#!/usr/bin/env bash
# Opens the TUI on fixture data (TestScreenshotTour in internal/tui) in a new Ghostty window and saves a PNG of each
# scene in the given directory (default docs/public/images). macOS only; the terminal running this script needs the
# Screen Recording permission for screencapture.
set -euo pipefail

out=$(cd "${1:-docs/public/images}" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

go test -c -o "$work/tui.test" ./internal/tui

ghostty_windows() {
	osascript -l JavaScript -e '
		ObjC.import("CoreGraphics");
		ObjC.deepUnwrap(ObjC.castRefToObject($.CGWindowListCopyWindowInfo($.kCGWindowListOptionOnScreenOnly, 0)))
			.filter(w => w.kCGWindowOwnerName === "Ghostty" && w.kCGWindowLayer === 0)
			.map(w => w.kCGWindowNumber)
			.join("\n")' | sort
}

before=$(ghostty_windows)
open -na Ghostty.app --args \
	--window-width=140 --window-height=40 \
	--window-save-state=never --quit-after-last-window-closed=true --confirm-close-surface=false \
	-e "$work/tui.test" -test.run '^TestScreenshotTour$' -screenshot.tour="$work"

window=""
for _ in $(seq 100); do
	window=$(comm -13 <(echo "$before") <(ghostty_windows) | head -1)
	[[ -n $window ]] && break
	sleep 0.2
done
[[ -n $window ]] || { echo "the Ghostty window did not open" >&2; exit 1; }

deadline=$((SECONDS + 120))
until [[ -e $work/finished ]]; do
	if [[ -e $work/ready ]]; then
		scene=$(cat "$work/ready")
		screencapture -x -o -l "$window" "$out/$scene.png"
		echo "saved $out/$scene.png"
		rm "$work/ready"
	fi
	((SECONDS < deadline)) || { echo "timed out waiting for the screenshot tour" >&2; exit 1; }
	sleep 0.2
done
