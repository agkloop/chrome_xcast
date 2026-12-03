#!/bin/sh
# Builds xcast-host and registers it as a Chrome native messaging host that
# only the given extension ID may launch. The helper runs inside a
# deny-by-default macOS sandbox (xcast.sb).
set -eu

# The extension's ID is fixed by the "key" in extension/manifest.json, so it is
# the same on every computer. Pass another ID only if you changed that key.
EXT_ID="${1:-khelfjkcpfdeeeiffeopogjohihedimo}"
if ! printf '%s' "$EXT_ID" | grep -Eq '^[a-p]{32}$'; then
  echo "usage: $0 [extension-id]   (32 letters a-p, from chrome://extensions)" >&2
  exit 1
fi
if [ "$(id -u)" -eq 0 ]; then
  echo "Do not run as root: the helper is a per-user install." >&2
  exit 1
fi

ROOT=$(cd "$(dirname "$0")/.." && pwd -P)
DEST="$HOME/Library/Application Support/XCast"
NMH="$HOME/Library/Application Support/Google/Chrome/NativeMessagingHosts"
ORIGIN="chrome-extension://$EXT_ID/"
TOOLCHAIN=$(awk '$1 == "toolchain" { print $2 }' "$ROOT/host/go.mod")

# These paths end up inside JSON, a sandbox profile parameter and two shell
# scripts written below, between double quotes.
case "$DEST$NMH" in
  *\"* | *\\* | *\$* | *\`* | *'
'*) echo "Unsupported character in home directory path." >&2; exit 1 ;;
esac

umask 077
mkdir -p "$DEST" "$DEST/data" "$NMH"
for d in "$DEST" "$DEST/data" "$NMH"; do
  # No symlinks planted by someone else, and nothing we do not own.
  if [ -L "$d" ] || [ ! -O "$d" ]; then
    echo "Refusing to install into $d (symlink or not owned by you)." >&2
    exit 1
  fi
done
chmod 700 "$DEST" "$DEST/data"
DEST=$(cd "$DEST" && pwd -P) # the sandbox matches real paths, not symlinks

GO=$(command -v go) || {
  echo "XCast's helper is built from source on your computer, which needs Go." >&2
  echo "Install it with:  brew install go    (or from https://go.dev/dl/), then run this again." >&2
  exit 1
}
echo "Building with $GO (toolchain $TOOLCHAIN, fetched and checksum-verified if needed)"
# Clean environment: no inherited GOFLAGS (-toolexec, -overlay), proxies or
# toolchain overrides can alter what gets compiled.
(cd "$ROOT/host" && env -i HOME="$HOME" PATH="$(dirname "$GO"):/usr/bin:/bin" \
  GOTOOLCHAIN="$TOOLCHAIN" GOPROXY=https://proxy.golang.org GOSUMDB=sum.golang.org \
  GOFLAGS=-mod=readonly CGO_ENABLED=0 \
  "$GO" build -trimpath -buildvcs=false \
  -ldflags "-s -w -X main.allowedOrigin=$ORIGIN" -o "$DEST/xcast-host.new" .)
mv -f "$DEST/xcast-host.new" "$DEST/xcast-host"
chmod 500 "$DEST/xcast-host"
# Hardened runtime: no code injection (DYLD_*), no debugger attach.
codesign --force --options runtime -s - "$DEST/xcast-host" 2>/dev/null || echo "warning: codesign failed; continuing unsigned" >&2

install -m 400 "$ROOT/install/xcast.sb" "$DEST/xcast.sb"

# ffmpeg, if you have it: the helper uses it to convert sound a TV refuses
# (5.1 AAC) while casting. The sandbox is told exactly which program that is
# and where its libraries live; nothing else may be started or read.
NONE=/var/empty/none
FFMPEG=$NONE FFLIB1=$NONE FFLIB2=$NONE
if ff=$(command -v ffmpeg 2>/dev/null); then
  ff=$(/bin/realpath "$ff" 2>/dev/null || printf '%s' "$ff") # the sandbox matches real paths
  case "$ff" in
    *\"* | *\\* | *\$* | *\`* | *'
'*) echo "Skipping ffmpeg: unsupported character in its path." >&2 ;;
    */Cellar/*) FFMPEG=$ff; FFLIB1="${ff%%/Cellar/*}/Cellar"; FFLIB2="${ff%%/Cellar/*}/opt" ;; # Homebrew
    /*) FFMPEG=$ff; [ -d "$(dirname "$(dirname "$ff")")/lib" ] && FFLIB1="$(dirname "$(dirname "$ff")")/lib" ;;
  esac
fi

# Chrome starts this wrapper; it puts the helper in the sandbox.
WRAPPER="$DEST/xcast-host-sandboxed"
write_wrapper() {
  rm -f "$WRAPPER"
  cat > "$WRAPPER" <<WRAP
#!/bin/sh
export XCAST_DATA="$DEST/data"
export XCAST_FFMPEG="$(ffmpeg_env)"
exec /usr/bin/sandbox-exec -D BIN="$DEST/xcast-host" -D DIR="$DEST" -D DATA="$DEST/data" -D FFMPEG="$FFMPEG" -D FFLIB1="$FFLIB1" -D FFLIB2="$FFLIB2" -f "$DEST/xcast.sb" "$DEST/xcast-host" "\$@"
WRAP
  chmod 500 "$WRAPPER"
}
ffmpeg_env() { [ "$FFMPEG" = "$NONE" ] || printf '%s' "$FFMPEG"; }
write_wrapper

# Refuse to install a sandbox that does not work on this macOS.
if ! "$WRAPPER" -selftest >/dev/null 2>&1; then
  echo "Sandbox self-test failed on this macOS version; not installing." >&2
  exit 1
fi
# ffmpeg has to start inside the sandbox too. If it does not (libraries in a
# place the rules above do not cover), XCast works as before, without converting.
if [ "$FFMPEG" != "$NONE" ] && ! "$WRAPPER" -ffcheck >/dev/null 2>&1; then
  echo "ffmpeg at $FFMPEG does not run inside the sandbox; installing without sound conversion." >&2
  FFMPEG=$NONE FFLIB1=$NONE FFLIB2=$NONE
  write_wrapper
fi

# Register with every Chrome channel that is present. Each keeps its own folder.
umask 077
for channel in "Chrome" "Chrome Beta" "Chrome Dev" "Chrome Canary"; do
  base="$HOME/Library/Application Support/Google/$channel"
  [ -d "$base" ] || continue
  dir="$base/NativeMessagingHosts"
  mkdir -p "$dir"
  if [ -L "$dir" ] || [ ! -O "$dir" ]; then
    echo "Skipping $channel: $dir is a symlink or not owned by you." >&2
    continue
  fi
  cat > "$dir/com.xcast.host.json" <<EOF2
{
  "name": "com.xcast.host",
  "description": "XCast helper",
  "path": "$WRAPPER",
  "type": "stdio",
  "allowed_origins": ["$ORIGIN"]
}
EOF2
  chmod 600 "$dir/com.xcast.host.json"
  echo "Registered: Google $channel"
done

# The command line (xcast <file>) runs the same helper in the same sandbox,
# which on top of the usual rules may read the one file named to it.
rm -f "$DEST/xcast-cli.sb"
{ cat "$ROOT/install/xcast.sb"; echo; echo ';; xcast <file>: the file named on the command line, and nothing else.'; echo '(allow file-read* (literal (param "FILE")))'; } > "$DEST/xcast-cli.sb"
chmod 400 "$DEST/xcast-cli.sb"
CLI="$DEST/xcast"
rm -f "$CLI"
cat > "$CLI" <<WRAP
#!/bin/sh
# xcast [-d tv] [-at time] [-title text] <file>   (xcast with no arguments says more)
export XCAST_DATA="$DEST/data"
export XCAST_FFMPEG="$(ffmpeg_env)"
for last; do :; done
FILE=/var/empty/none
RESOLVED=
case "\${last:-}" in
  ""|-*) ;;
  *) if [ -f "\$last" ]; then
       # The sandbox matches real paths, not symlinks.
       FILE=\$(/bin/realpath "\$last" 2>/dev/null) || FILE="\$(cd "\$(dirname "\$last")" && pwd -P)/\$(basename "\$last")"
       RESOLVED=yes
     fi ;;
esac
if [ -n "\$RESOLVED" ]; then set -- -resolved "\$FILE" "\$@"; fi
exec /usr/bin/sandbox-exec -D BIN="$DEST/xcast-host" -D DIR="$DEST" -D DATA="$DEST/data" -D FFMPEG="$FFMPEG" -D FFLIB1="$FFLIB1" -D FFLIB2="$FFLIB2" -D FILE="\$FILE" -f "$DEST/xcast-cli.sb" "$DEST/xcast-host" -play "\$@"
WRAP
chmod 500 "$CLI"

echo "Installed:  $DEST/xcast-host"
echo "SHA-256:    $(shasum -a 256 "$DEST/xcast-host" | cut -d' ' -f1)"
echo "Allowed:    $ORIGIN"
echo "Sandbox:    active (self-test passed)"
if [ "$FFMPEG" != "$NONE" ]; then
  echo "Converter:  $FFMPEG (5.1 AAC sound is converted to Dolby Digital while casting)"
else
  echo "Converter:  none. A video with 5.1 AAC sound stops on many TVs; to cast those,"
  echo "            install ffmpeg (brew install ffmpeg) and run this again."
fi
echo
echo "Next:"
echo "  1. chrome://extensions > Developer mode > Load unpacked > $ROOT/extension"
echo "  2. Play a video, click the XCast icon, pick your TV, click Cast."
echo "  3. The first time, macOS asks to let \"xcast-host\" find devices on your network: Allow."
echo "     (System Settings > Privacy & Security > Local Network, if you missed it.)"
echo "Check TVs from the terminal:  \"$WRAPPER\" -discover"
echo
echo "Cast a file from this computer:  \"$CLI\" movie.mp4"
echo "To type just xcast, link it into a folder on your PATH, for example:"
echo "  ln -sf \"$CLI\" /opt/homebrew/bin/xcast"
