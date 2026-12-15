#!/usr/bin/env sh
set -eu

REPO="${GENTLE_ODD_REPO:-Nathanael-Huaman/gentle-odd}"
PLUGIN_DIR="$HOME/.gemini/config/plugins/gentle-odd"
BIN_LINK="$HOME/.local/bin/gentle-odd"

FROM_SOURCE=0
NO_ENABLE=0
VERSION="${GENTLE_ODD_VERSION:-}"
TMP_DIR=""

usage() {
  cat <<'EOF'
Usage: install.sh [OPTIONS]

Install the Gentle ODD Antigravity plugin and CLI binary.

Options:
  --from-source        Build and install from a local gentle-odd checkout
  --version <vX.Y.Z>   Install a specific GitHub release tag (default: latest)
  --no-enable          Skip running "agy plugin enable" and "agy plugin validate"
  -h, --help           Show this help message

Environment variables:
  GENTLE_ODD_REPO      GitHub repo in owner/name form (default: Nathanael-Huaman/gentle-odd)
  GENTLE_ODD_VERSION   Release tag to install when --version is omitted
EOF
}

log() {
  printf '%s\n' "$*"
}

warn() {
  printf 'warning: %s\n' "$*" >&2
}

die() {
  printf 'error: %s\n' "$*" >&2
  exit 1
}

cleanup() {
  if [ -n "$TMP_DIR" ] && [ -d "$TMP_DIR" ]; then
    rm -rf "$TMP_DIR"
  fi
}

trap cleanup EXIT INT TERM

while [ "$#" -gt 0 ]; do
  case "$1" in
    --from-source)
      FROM_SOURCE=1
      shift
      ;;
    --version)
      [ "$#" -ge 2 ] || die "--version requires an argument (e.g. v1.5.5)"
      VERSION="$2"
      shift 2
      ;;
    --version=*)
      VERSION="${1#--version=}"
      [ -n "$VERSION" ] || die "--version requires a non-empty value"
      shift
      ;;
    --no-enable)
      NO_ENABLE=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      die "unknown option: $1 (use --help for usage)"
      ;;
  esac
done

detect_platform() {
  raw_os="$(uname -s)"
  case "$raw_os" in
    Darwin) OS="darwin" ;;
    Linux)  OS="linux" ;;
    *)      die "unsupported operating system: $raw_os (supported: darwin, linux)" ;;
  esac

  raw_arch="$(uname -m)"
  case "$raw_arch" in
    arm64|aarch64) ARCH="arm64" ;;
    x86_64|amd64)  ARCH="amd64" ;;
    *)             die "unsupported architecture: $raw_arch (supported: amd64, arm64)" ;;
  esac
}

download_file() {
  url="$1"
  dest="$2"
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL "$url" -o "$dest"
  elif command -v wget >/dev/null 2>&1; then
    wget -qO "$dest" "$url"
  else
    die "neither curl nor wget is installed"
  fi
}

fetch_text() {
  url="$1"
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL "$url"
  elif command -v wget >/dev/null 2>&1; then
    wget -qO- "$url"
  else
    die "neither curl nor wget is installed"
  fi
}

compute_sha256() {
  file="$1"
  if [ "$OS" = "darwin" ] && command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$file" | awk '{print $1}'
  elif command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$file" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$file" | awk '{print $1}'
  else
    die "neither shasum nor sha256sum is available for SHA-256 verification"
  fi
}

verify_checksum() {
  archive_path="$1"
  archive_name="$2"
  checksums_path="$3"

  expected="$(awk -v target="$archive_name" '
    {
      f = $2
      sub(/^\*/, "", f)
      if (f == target) {
        print $1
        exit
      }
    }
  ' "$checksums_path")"

  [ -n "$expected" ] || die "checksum entry for $archive_name not found in checksums.txt"

  actual="$(compute_sha256 "$archive_path")"
  if [ "$actual" != "$expected" ]; then
    die "SHA-256 verification failed for $archive_name (expected $expected, got $actual)"
  fi
  log "Verified SHA-256 for $archive_name"
}

resolve_latest_version() {
  api_url="https://api.github.com/repos/$REPO/releases/latest"
  response="$(fetch_text "$api_url")" || die "failed to query latest release from $api_url"
  tag="$(printf '%s\n' "$response" | grep '"tag_name"' | head -n 1 | sed 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/')"
  [ -n "$tag" ] || die "could not determine latest release tag from $api_url"
  VERSION="$tag"
}

sync_plugin_files() {
  src_root="$1"

  mkdir -p "$PLUGIN_DIR" "$PLUGIN_DIR/scripts"

  src_real="$(cd "$src_root" && pwd -P)"
  dst_real="$(cd "$PLUGIN_DIR" && pwd -P)"
  if [ "$src_real" = "$dst_real" ]; then
    log "Source directory is already $PLUGIN_DIR; keeping plugin files in place (.state preserved)."
    return 0
  fi

  for f in plugin.json hooks.json mcp_config.json README.md; do
    if [ -f "$src_root/$f" ]; then
      cp "$src_root/$f" "$PLUGIN_DIR/$f"
    fi
  done

  # Replace managed directories cleanly without ever touching $PLUGIN_DIR/.state
  for d in rules skills agents assets; do
    if [ -d "$src_root/$d" ]; then
      rm -rf "$PLUGIN_DIR/$d"
      cp -R "$src_root/$d" "$PLUGIN_DIR/$d"
    fi
  done

  if [ -d "$src_root/scripts/src" ]; then
    rm -rf "$PLUGIN_DIR/scripts/src"
    cp -R "$src_root/scripts/src" "$PLUGIN_DIR/scripts/src"
  fi
}

install_binary_atomic() {
  built_bin="$1"
  target_bin="$PLUGIN_DIR/scripts/gentle-odd"
  stage_bin="$PLUGIN_DIR/scripts/.gentle-odd.stage.$$"

  mkdir -p "$PLUGIN_DIR/scripts"
  cp "$built_bin" "$stage_bin"
  chmod 755 "$stage_bin"

  # Fresh inode replacement prevents macOS Apple Silicon code-signature SIGKILL 137
  rm -f "$target_bin"
  mv "$stage_bin" "$target_bin"
  chmod 755 "$target_bin"

  if [ "$OS" = "darwin" ] && command -v codesign >/dev/null 2>&1; then
    codesign -s - --force "$target_bin" >/dev/null 2>&1 || warn "ad-hoc codesign failed for $target_bin"
  fi
}

detect_source_dir() {
  script_dir=""
  case "$0" in
    */*)
      script_dir="$(cd "$(dirname "$0")" 2>/dev/null && pwd -P || true)"
      ;;
  esac

  if [ -n "$script_dir" ] && [ -f "$script_dir/plugin.json" ] && [ -f "$script_dir/scripts/src/go.mod" ]; then
    printf '%s\n' "$script_dir"
    return 0
  fi

  cwd_dir="$(pwd -P)"
  if [ -f "$cwd_dir/plugin.json" ] && [ -f "$cwd_dir/scripts/src/go.mod" ]; then
    printf '%s\n' "$cwd_dir"
    return 0
  fi

  die "--from-source requires running from a gentle-odd repository containing plugin.json and scripts/src/go.mod"
}

read_plugin_version() {
  manifest="$1"
  v=""
  if [ -f "$manifest" ]; then
    v="$(sed -n 's/.*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$manifest" | head -n 1 || true)"
  fi
  if [ -z "$v" ]; then
    v="dev"
  fi
  printf '%s\n' "$v"
}

install_from_source() {
  command -v go >/dev/null 2>&1 || die "go is required for --from-source installation"

  src_dir="$(detect_source_dir)"
  plugin_version="$(read_plugin_version "$src_dir/plugin.json")"
  log "Building gentle-odd from source: $src_dir ($OS/$ARCH, version=$plugin_version)"

  built_bin="$TMP_DIR/gentle-odd"
  (
    cd "$src_dir/scripts/src"
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${plugin_version}" -o "$built_bin" ./cmd/gentle-odd
  )

  sync_plugin_files "$src_dir"
  install_binary_atomic "$built_bin"
  INSTALLED_SOURCE="source ($src_dir)"
}

install_from_release() {
  if [ -z "$VERSION" ]; then
    log "Resolving latest release for $REPO..."
    resolve_latest_version
  fi

  archive_name="gentle-odd-${VERSION}-${OS}-${ARCH}.tar.gz"
  base_url="https://github.com/$REPO/releases/download/$VERSION"
  archive_path="$TMP_DIR/$archive_name"
  checksums_path="$TMP_DIR/checksums.txt"
  extract_dir="$TMP_DIR/extract"

  log "Downloading $archive_name from $REPO ($VERSION)..."
  download_file "$base_url/$archive_name" "$archive_path" || die "failed to download $base_url/$archive_name"
  download_file "$base_url/checksums.txt" "$checksums_path" || die "failed to download $base_url/checksums.txt"

  verify_checksum "$archive_path" "$archive_name" "$checksums_path"

  mkdir -p "$extract_dir"
  tar -xzf "$archive_path" -C "$extract_dir"

  [ -f "$extract_dir/plugin.json" ] || die "release archive is missing plugin.json"
  [ -f "$extract_dir/scripts/gentle-odd" ] || die "release archive is missing scripts/gentle-odd"

  sync_plugin_files "$extract_dir"
  install_binary_atomic "$extract_dir/scripts/gentle-odd"
  INSTALLED_SOURCE="release $VERSION ($OS/$ARCH)"
}

post_install() {
  mkdir -p "$HOME/.local/bin"
  ln -sf "$PLUGIN_DIR/scripts/gentle-odd" "$BIN_LINK"

  if [ "$NO_ENABLE" -eq 0 ]; then
    if command -v agy >/dev/null 2>&1; then
      if ! agy plugin enable gentle-odd; then
        warn "agy plugin enable gentle-odd returned a non-zero exit status"
      fi
      if ! agy plugin validate "$PLUGIN_DIR" --strict; then
        warn "agy plugin validate \"$PLUGIN_DIR\" --strict returned a non-zero exit status"
      fi
    else
      warn "agy CLI not found in PATH; skipping plugin enable/validate"
      log "  Run later: agy plugin enable gentle-odd && agy plugin validate \"$PLUGIN_DIR\" --strict"
    fi
  fi

  log ""
  log "Gentle ODD installed successfully ($INSTALLED_SOURCE)."
  log "  Plugin dir : $PLUGIN_DIR"
  log "  CLI symlink: $BIN_LINK"
  log "  State dir  : $PLUGIN_DIR/.state (preserved)"

  case ":${PATH:-}:" in
    *":$HOME/.local/bin:"*) ;;
    *)
      log ""
      log "Hint: $HOME/.local/bin is not in your PATH. Add it to your shell profile:"
      log "  export PATH=\"\$HOME/.local/bin:\$PATH\""
      ;;
  esac

  if ! command -v engram >/dev/null 2>&1; then
    log ""
    log "Optional: 'engram' was not found in PATH. Install Engram for persistent odd/<feature>/tasks MCP memory."
  fi
}

main() {
  detect_platform
  TMP_DIR="$(mktemp -d)"

  if [ "$FROM_SOURCE" -eq 1 ]; then
    install_from_source
  else
    install_from_release
  fi

  post_install
}

main
