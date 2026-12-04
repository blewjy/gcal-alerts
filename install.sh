#!/usr/bin/env bash
#
# gcal-alerts installer — no Homebrew required.
#
#   curl -fsSL https://raw.githubusercontent.com/blewjy/gcal-alerts/main/install.sh | bash
#
# Downloads the latest release, verifies it against the published checksums, and
# installs the binary. Optionally installs terminal-notifier (click-to-join
# notifications); without it gcal-alerts still notifies via /usr/bin/osascript.
#
# Flags:
#   --prefix DIR                  install prefix (default: ~/.local)
#   --version vX.Y.Z              install a specific release (default: latest)
#   --with-terminal-notifier      install terminal-notifier even if not required
#   --no-terminal-notifier        never install terminal-notifier
#   --uninstall                   remove the binary and the LaunchAgent
#   -h, --help                    show this help
#
# Environment equivalents: GCAL_ALERTS_PREFIX, GCAL_ALERTS_VERSION,
# GCAL_ALERTS_NOTIFIER=auto|always|never
#
set -euo pipefail

REPO="blewjy/gcal-alerts"
BIN="gcal-alerts"
LABEL="com.gcal-alerts.agent"
NOTIFIER_REPO="julienxx/terminal-notifier"

PREFIX="${GCAL_ALERTS_PREFIX:-$HOME/.local}"
VERSION="${GCAL_ALERTS_VERSION:-latest}"
NOTIFIER="${GCAL_ALERTS_NOTIFIER:-auto}"
UNINSTALL=0

# ---------------------------------------------------------------- output helpers
if [ -t 1 ]; then
  BOLD=$'\033[1m'; DIM=$'\033[2m'; RED=$'\033[31m'; GREEN=$'\033[32m'; YELLOW=$'\033[33m'; RESET=$'\033[0m'
else
  BOLD=""; DIM=""; RED=""; GREEN=""; YELLOW=""; RESET=""
fi

info()  { printf '%s\n' "$*"; }
step()  { printf '%s==>%s %s\n' "$BOLD" "$RESET" "$*"; }
ok()    { printf '%s  ✓%s %s\n' "$GREEN" "$RESET" "$*"; }
warn()  { printf '%s  !%s %s\n' "$YELLOW" "$RESET" "$*" >&2; }
die()   { printf '%serror:%s %s\n' "$RED" "$RESET" "$*" >&2; exit 1; }

usage() {
  cat <<'USAGE'
gcal-alerts installer — no Homebrew required.

  curl -fsSL https://raw.githubusercontent.com/blewjy/gcal-alerts/main/install.sh | bash

Downloads the latest release, verifies it against the published checksums, and
installs the binary. Optionally installs terminal-notifier (click-to-join
notifications); without it gcal-alerts still notifies via /usr/bin/osascript.

Flags:
  --prefix DIR                install prefix (default: ~/.local)
  --version vX.Y.Z            install a specific release (default: latest)
  --with-terminal-notifier    install terminal-notifier even if not required
  --no-terminal-notifier      never install terminal-notifier
  --uninstall                 remove the binary and the LaunchAgent
  -h, --help                  show this help

Environment equivalents: GCAL_ALERTS_PREFIX, GCAL_ALERTS_VERSION,
GCAL_ALERTS_NOTIFIER=auto|always|never
USAGE
}

# ---------------------------------------------------------------- argument parsing
while [ $# -gt 0 ]; do
  case "$1" in
    --prefix)        [ $# -ge 2 ] || die "--prefix needs a directory"; PREFIX="$2"; shift 2 ;;
    --prefix=*)      PREFIX="${1#*=}"; shift ;;
    --version)       [ $# -ge 2 ] || die "--version needs a tag"; VERSION="$2"; shift 2 ;;
    --version=*)     VERSION="${1#*=}"; shift ;;
    --with-terminal-notifier) NOTIFIER="always"; shift ;;
    --no-terminal-notifier)   NOTIFIER="never"; shift ;;
    --uninstall)     UNINSTALL=1; shift ;;
    -h|--help)       usage; exit 0 ;;
    *)               die "unknown argument: $1 (try --help)" ;;
  esac
done

case "$PREFIX" in
  /*) : ;;
  *)  die "--prefix must be an absolute path (got: $PREFIX)" ;;
esac

BIN_PATH="$PREFIX/bin/$BIN"
PLIST="$HOME/Library/LaunchAgents/$LABEL.plist"

require() {
  command -v "$1" >/dev/null 2>&1 || die "$1 is required but was not found"
}

# ---------------------------------------------------------------- uninstall
if [ "$UNINSTALL" -eq 1 ]; then
  step "Uninstalling $BIN"

  if [ -f "$PLIST" ]; then
    launchctl bootout "gui/$(id -u)" "$PLIST" >/dev/null 2>&1 || true
    rm -f "$PLIST"
    ok "removed LaunchAgent $LABEL"
  fi

  if [ -e "$BIN_PATH" ]; then
    rm -f "$BIN_PATH"
    ok "removed $BIN_PATH"
  else
    warn "$BIN_PATH was not installed"
  fi

  info ""
  info "Kept your data: $HOME/.config/gcal-alerts (token, config, state)"
  info "Delete it with: rm -rf \"$HOME/.config/gcal-alerts\""
  exit 0
fi

# ---------------------------------------------------------------- preflight
step "Installing $BIN into $PREFIX"
require curl
require tar
require shasum

[ "$(uname -s)" = "Darwin" ] || die "gcal-alerts only runs on macOS"

case "$(uname -m)" in
  arm64|x86_64) : ;;
  *) warn "untested architecture $(uname -m); the release ships a universal binary" ;;
esac

TMP="$(mktemp -d "${TMPDIR:-/tmp}/gcal-alerts.XXXXXX")"
cleanup() { rm -rf "$TMP"; }
trap cleanup EXIT INT TERM

# ---------------------------------------------------------------- resolve release
api="https://api.github.com/repos/$REPO/releases"
if [ "$VERSION" = "latest" ]; then
  step "Resolving the latest release"
  VERSION="$(curl -fsSL --max-time 30 "$api/latest" | sed -n 's/.*"tag_name": *"\([^"]*\)".*/\1/p' | head -1)"
  [ -n "$VERSION" ] || die "could not resolve the latest release (GitHub API rate limit?); pass --version vX.Y.Z"
fi
ok "release $VERSION"

ASSET="${BIN}_${VERSION#v}_darwin_all.tar.gz"
BASE="https://github.com/$REPO/releases/download/$VERSION"

# ---------------------------------------------------------------- download + verify
step "Downloading $ASSET"
curl -fsSL --max-time 300 -o "$TMP/$ASSET" "$BASE/$ASSET" \
  || die "download failed: $BASE/$ASSET"
curl -fsSL --max-time 60 -o "$TMP/checksums.txt" "$BASE/checksums.txt" \
  || die "could not download checksums.txt"

expected="$(awk -v f="$ASSET" '$2 == f {print $1; exit}' "$TMP/checksums.txt")"
[ -n "$expected" ] || die "no checksum listed for $ASSET"

actual="$(shasum -a 256 "$TMP/$ASSET" | awk '{print $1}')"
if [ "$expected" != "$actual" ]; then
  die "checksum mismatch for $ASSET
  expected $expected
  actual   $actual"
fi
ok "checksum verified (${expected:0:12}…)"

step "Installing binary"
mkdir -p "$PREFIX/bin"
tar -xzf "$TMP/$ASSET" -C "$TMP"
[ -f "$TMP/$BIN" ] || die "archive did not contain $BIN"
install -m 0755 "$TMP/$BIN" "$BIN_PATH"
ok "$("$BIN_PATH" version)"

# ---------------------------------------------------------------- terminal-notifier
# Notifications work without this (osascript fallback), but only
# terminal-notifier supports click-to-open and notification grouping.
find_notifier() {
  command -v terminal-notifier 2>/dev/null && return 0
  for candidate in \
    "/opt/homebrew/bin/terminal-notifier" \
    "/usr/local/bin/terminal-notifier" \
    "$PREFIX/opt/terminal-notifier/terminal-notifier.app/Contents/MacOS/terminal-notifier" \
    "$HOME/.local/opt/terminal-notifier/terminal-notifier.app/Contents/MacOS/terminal-notifier"
  do
    [ -x "$candidate" ] && { printf '%s\n' "$candidate"; return 0; }
  done
  return 1
}

install_notifier() {
  if command -v brew >/dev/null 2>&1; then
    step "Installing terminal-notifier with Homebrew"
    if brew install terminal-notifier >/dev/null 2>&1; then
      ok "terminal-notifier $(command -v terminal-notifier)"
      return 0
    fi
    warn "brew install terminal-notifier failed; trying the release zip"
  fi

  step "Installing terminal-notifier from its GitHub release"
  tag="$(curl -fsSL --max-time 30 "https://api.github.com/repos/$NOTIFIER_REPO/releases/latest" \
        | sed -n 's/.*"tag_name": *"\([^"]*\)".*/\1/p' | head -1)"
  [ -n "$tag" ] || { warn "could not resolve terminal-notifier's latest release"; return 1; }

  zip="terminal-notifier-$tag.zip"
  url="https://github.com/$NOTIFIER_REPO/releases/download/$tag/$zip"
  mkdir -p "$PREFIX/opt/terminal-notifier"
  if ! curl -fsSL --max-time 300 -o "$TMP/$zip" "$url"; then
    warn "download failed: $url"
    return 1
  fi
  if ! unzip -q -o "$TMP/$zip" -d "$PREFIX/opt/terminal-notifier"; then
    warn "could not unzip $zip"
    return 1
  fi

  app="$PREFIX/opt/terminal-notifier/terminal-notifier.app"
  inner="$app/Contents/MacOS/terminal-notifier"
  if [ ! -x "$inner" ]; then
    warn "terminal-notifier.app not found after unzip"
    return 1
  fi

  # Put it on PATH (and make it findable by the launchd agent).
  ln -sf "$inner" "$PREFIX/bin/terminal-notifier"
  ok "terminal-notifier $tag ($inner)"
}

if notifier_path="$(find_notifier)"; then
  ok "terminal-notifier already present ($notifier_path)"
else
  case "$NOTIFIER" in
    never)
      warn "terminal-notifier not installed (--no-terminal-notifier)"
      ;;
    always|auto)
      if ! install_notifier; then
        warn "terminal-notifier is unavailable; notifications will use /usr/bin/osascript"
        warn "click-to-open will not work until you install it: brew install terminal-notifier"
      fi
      ;;
    *) die "invalid GCAL_ALERTS_NOTIFIER=$NOTIFIER (auto|always|never)" ;;
  esac
fi

# ---------------------------------------------------------------- PATH advice
case ":$PATH:" in
  *":$PREFIX/bin:"*) : ;;
  *)
    warn "$PREFIX/bin is not on your PATH"
    info  "  Add this to ~/.zshrc, then open a new terminal:"
    info  "    export PATH=\"$PREFIX/bin:\$PATH\""
    ;;
esac

# ---------------------------------------------------------------- next steps
info ""
step "Installed $BIN_PATH"
info ""
info "  ${BOLD}Next:${RESET}"
info "    $BIN auth login        # authorize Google Calendar in your browser"
info "    $BIN test-notify       # check notifications appear"
info "    $BIN upcoming          # see the next 24 hours"
info "    $BIN service install   # run in the background from now on"
info ""
info "  ${DIM}Set System Settings → Notifications → terminal-notifier to Persistent${RESET}"
info "  ${DIM}so meeting alerts stay on screen. Logs: ~/Library/Logs/gcal-alerts.log${RESET}"
