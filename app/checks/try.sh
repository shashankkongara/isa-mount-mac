#!/bin/bash
# Installs ISA Mount on a spare Mac (such as a GitHub runner), with a stand-in for
# Google Drive instead of a real account, checks the app's logic, and takes pictures
# of its windows into build/pictures.
#
# Not for a Mac where you use ISA Mount; it stops when it finds one there.
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
WORK="$(mktemp -d)"
STAND_IN=127.0.0.1:9000
SUPPORT="$HOME/Library/Application Support/ISA Mount"
APP="/Applications/ISA Mount.app"
export PICTURES="$ROOT/build/pictures" ISAMOUNT_CLIENT_ID=check ISAMOUNT_CLIENT_SECRET=check
for f in "$APP" "$SUPPORT/config.json"; do
  [ ! -e "$f" ] || { echo "ISA Mount is in use on this Mac ($f exists)." >&2; exit 1; }
done

echo "==> A copy of the source that talks to the stand-in"
cp -R "$ROOT/app" "$ROOT/engine" "$ROOT/docs" "$ROOT/build.sh" "$WORK/"
rm -f "$WORK/app/Sources/Secrets.swift"
sed -i '' "s#\"https://www.googleapis.com\"#\"http://$STAND_IN\"#; s#\"https://oauth2.googleapis.com/token\"#\"http://$STAND_IN/token\"#" \
  "$WORK/app/Sources/Config.swift" "$WORK/engine/drive.go"
if grep -n '= "https://.*googleapis.com' "$WORK/app/Sources/Config.swift" "$WORK/engine/drive.go"; then exit 1; fi

echo "==> Build"
(cd "$WORK/engine" && go test -c -tags nofuse -o "$WORK/stand-in" .)
bash "$WORK/build.sh" >"$WORK/build.log" 2>&1 || { cat "$WORK/build.log"; exit 1; }
SOURCES=("$WORK"/app/Sources/*.swift)
xcrun swiftc -D CHECKS -swift-version 5 -target "$(uname -m)-apple-macos15.0" -o "$WORK/checks" \
  "${SOURCES[@]}" "$WORK/app/checks/main.swift"

echo "==> Install, with two accounts already signed in"
ISAMOUNT_STAND_IN=$STAND_IN "$WORK/stand-in" -test.run TestStandIn -test.timeout 0 >"$WORK/stand-in.log" 2>&1 &
trap 'kill %1 2>/dev/null || true' EXIT
cp -R "$WORK/build/ISAMount.noindex/ISA Mount.app" "$APP"
mkdir -p "$SUPPORT"
for a in anna ben; do echo "{\"refresh_token\":\"$a\"}" > "$SUPPORT/token-$a.json"; done
cat > "$SUPPORT/config.json" <<JSON
{"client_id":"check","client_secret":"check","token_file":"$SUPPORT/token.json","cache_max_gb":0,"ahead_mb":1024,"workers":8,
 "accounts":[{"id":"anna","email":"anna@example.com","token_file":"$SUPPORT/token-anna.json","can_write":true},
             {"id":"ben","email":"ben@example.com","token_file":"$SUPPORT/token-ben.json","can_write":false}],
 "mounts":[{"name":"My Drive","id":"root","kind":"my_drive","account":"anna"},
           {"name":"My Drive","id":"root","kind":"my_drive","account":"ben"}]}
JSON

show_log() { echo "--- engine log"; tail -40 "$HOME/Library/Logs/ISA Mount.log" || true; }

echo "==> Open the app"
mkdir -p "$PICTURES"
open "$APP"
for _ in $(seq 60); do mount | grep -q "ISA Mount" && break; sleep 1; done
mount | grep "ISA Mount" || { show_log; echo "The drive never appeared." >&2; exit 1; }
ls -lR "$HOME/ISA Mount/"
sleep 4
screencapture -x "$PICTURES/screen.png" || echo "(no pictures on this Mac)"
pkill -x "ISA Mount"
sleep 1
ID=$(defaults read "$APP/Contents/Info" CFBundleIdentifier)
defaults write "$ID" look.mode dark
defaults write "$ID" look.theme ember
open "$APP"
sleep 4
screencapture -x "$PICTURES/screen dark.png" || true
pkill -x "ISA Mount"
sleep 1
defaults delete "$ID" look.mode
defaults delete "$ID" look.theme

echo "==> Check the app's logic"
# Inside the app, so that it counts as the installed one.
cp "$WORK/checks" "$APP/Contents/MacOS/checks"
"$APP/Contents/MacOS/checks" || { show_log; exit 1; }
rm "$APP/Contents/MacOS/checks"

echo "==> Unmount"
launchctl bootout "gui/$(id -u)/com.isamount.engine"
for _ in $(seq 30); do mount | grep -q "ISA Mount" || exit 0; sleep 1; done
show_log; echo "The drive is still mounted." >&2; exit 1
