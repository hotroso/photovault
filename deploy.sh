#!/usr/bin/env bash
#
# deploy.sh — build and run PhotoVault on Linux/Ubuntu.
#
# Usage:
#   ./deploy.sh                   build (tidy + vet + 3 binaries) then RUN server
#   ./deploy.sh build             build only
#   ./deploy.sh run               run server (builds first if binaries are missing)
#   ./deploy.sh verify            build and run verify (SHA-256 integrity check)
#   ./deploy.sh reindex           build and run reindex (rebuild Postgres index from disk)
#   ./deploy.sh install-service   install and enable systemd service
#
# All connection settings (Postgres/Redis/IP/port/TLS) are read from .env (see .env.example).

set -euo pipefail

# ---- Project directory = directory containing this script ----
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$SCRIPT_DIR"

BIN_DIR="$SCRIPT_DIR/bin"
SERVER_BIN="$BIN_DIR/server"
VERIFY_BIN="$BIN_DIR/verify"
REINDEX_BIN="$BIN_DIR/reindex"

# ---- Log helpers ----
c_info()  { printf '\033[1;34m[deploy]\033[0m %s\n' "$*"; }
c_ok()    { printf '\033[1;32m[deploy]\033[0m %s\n' "$*"; }
c_warn()  { printf '\033[1;33m[deploy]\033[0m %s\n' "$*"; }
c_err()   { printf '\033[1;31m[deploy]\033[0m %s\n' "$*" >&2; }

# ---- Check Go toolchain ----
require_go() {
  if ! command -v go >/dev/null 2>&1; then
    c_err "Go is not installed. Install via:  sudo snap install go --classic   (or https://go.dev/dl)"
    exit 1
  fi
  c_info "Go: $(go version)"
}

# ---- Check .env ----
require_env() {
  if [[ ! -f "$SCRIPT_DIR/.env" ]]; then
    if [[ -f "$SCRIPT_DIR/.env.example" ]]; then
      c_warn ".env not found — created from .env.example. Edit .env with real values and re-run."
      cp "$SCRIPT_DIR/.env.example" "$SCRIPT_DIR/.env"
      exit 1
    fi
    c_err "Both .env and .env.example are missing."
    exit 1
  fi
}

# ---- Build ----
do_build() {
  require_go
  mkdir -p "$BIN_DIR"

  c_info "go mod tidy (downloading dependencies & updating go.sum)..."
  go mod tidy

  c_info "go vet..."
  go vet ./...

  c_info "building server / verify / reindex..."
  # Disable CGO for portable static binaries.
  CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o "$SERVER_BIN"  ./cmd/server
  CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o "$VERIFY_BIN"  ./cmd/verify
  CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o "$REINDEX_BIN" ./cmd/reindex

  c_ok "Build complete -> $BIN_DIR"
}

ensure_built() {
  if [[ ! -x "$SERVER_BIN" ]]; then
    c_info "Binaries not found — building first."
    do_build
  fi
}

# ---- Run commands ----
do_run() {
  require_env
  ensure_built
  c_info "Starting server... (Ctrl+C to stop)"
  exec "$SERVER_BIN" -env "$SCRIPT_DIR/.env"
}

do_verify() {
  require_env
  ensure_built
  c_info "Running verify..."
  exec "$VERIFY_BIN" -env "$SCRIPT_DIR/.env"
}

do_reindex() {
  require_env
  ensure_built
  c_info "Running reindex..."
  exec "$REINDEX_BIN" -env "$SCRIPT_DIR/.env"
}

# ---- Install systemd service ----
do_install_service() {
  require_env
  do_build

  local unit="/etc/systemd/system/photovault.service"
  local user; user="$(id -un)"

  c_info "Writing systemd unit at $unit (requires sudo)..."
  sudo tee "$unit" >/dev/null <<EOF
[Unit]
Description=PhotoVault (Nextcloud-compatible raw photo backup server)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=$user
WorkingDirectory=$SCRIPT_DIR
ExecStart=$SERVER_BIN -env $SCRIPT_DIR/.env
Restart=on-failure
RestartSec=3
# Basic hardening
NoNewPrivileges=true
ProtectSystem=full

[Install]
WantedBy=multi-user.target
EOF

  sudo systemctl daemon-reload
  sudo systemctl enable --now photovault.service
  c_ok "Service installed and started. View logs:  journalctl -u photovault -f"
}

# ---- Dispatch ----
cmd="${1:-deploy}"
case "$cmd" in
  deploy)          do_build; do_run ;;
  build)           do_build ;;
  run)             do_run ;;
  verify)          do_verify ;;
  reindex)         do_reindex ;;
  install-service) do_install_service ;;
  *)
    c_err "Unknown command: $cmd"
    echo "Usage: $0 [deploy|build|run|verify|reindex|install-service]" >&2
    exit 1
    ;;
esac
