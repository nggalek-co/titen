#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
[ "$(uname -s)" = Darwin ] || { echo "macOS is required" >&2; exit 1; }

version="${TITEN_VERSION:-dev}"
case "$version" in ""|*[!A-Za-z0-9._+-]*) echo "Invalid version" >&2; exit 1;; esac
arch="${TITEN_ARCH:-$(go env GOARCH)}"
bundle="${1:-build/Titen.app}"
[ -d "$bundle" ] || { echo "App bundle not found: $bundle" >&2; exit 1; }

stage=$(mktemp -d "${TMPDIR:-/tmp}/titen-dmg.XXXXXX")
trap 'rm -rf "$stage"' EXIT

cp -R "$bundle" "$stage/Titen.app"
ln -s /Applications "$stage/Applications"
cat > "$stage/Install Titen.txt" <<'TXT'
Titen Installation (macOS)

1. Drag Titen.app into the Applications folder.
2. Open Titen from Applications.
   Note: Titen builds distributed via GitHub are self-signed (not Apple-notarized).
   If macOS blocks the first launch, right-click Titen.app in Applications and choose Open,
   or run:
     xattr -dr com.apple.quarantine /Applications/Titen.app
3. Complete the onboarding screen to grant Microphone and Screen & System Audio Recording permissions.
   Titen only captures audio for meeting transcription, never video.
TXT

mkdir -p dist
dmg="dist/Titen-${version}-macos-${arch}.dmg"
rm -f "$dmg" "$dmg.sha256"
hdiutil create \
  -volname "Install Titen" \
  -srcfolder "$stage" \
  -ov \
  -format UDZO \
  "$dmg" >/dev/null
(cd dist && shasum -a 256 "$(basename "$dmg")" > "$(basename "$dmg").sha256")
echo "Packaged $dmg"
