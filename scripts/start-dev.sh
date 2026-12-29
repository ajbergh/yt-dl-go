#!/usr/bin/env bash
set -e

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SERVER_DIR="$REPO_ROOT/src/server"
DATA_DIR="${YTDL_DATA_DIR:-${XDG_DATA_HOME:-$HOME/.local/share}/yt-dl-go}"
FRONTEND_PORT="${FRONTEND_PORT:-5173}"
BACKEND_PORT="${BACKEND_PORT:-8080}"

echo ""
echo "=========================================================================="
echo "                   YouTube Downloader - Dev Environment                   "
echo "=========================================================================="
echo ""
echo "  [Frontend - Vite Development Server]"
echo "    Local:   http://localhost:${FRONTEND_PORT}/"
echo ""
echo "  [Backend - Go API Service]"
echo "    Local:   http://localhost:${BACKEND_PORT}/"
echo "    Health:  http://127.0.0.1:${BACKEND_PORT}/api/health"
echo ""
echo "  Data directory: ${DATA_DIR}"
echo "=========================================================================="
echo "  Press [Ctrl+C] to stop all development services."
echo "=========================================================================="
echo ""

cleanup() {
    echo ""
    echo "Stopping dev instances..."
    kill $(jobs -p) 2>/dev/null || true
    echo "Dev instances stopped."
}

trap cleanup EXIT INT TERM

# Start Backend
export CGO_ENABLED=0
export ADDR="127.0.0.1:${BACKEND_PORT}"
export DATA_DIR="${DATA_DIR}"
export NO_BROWSER=1
(cd "$SERVER_DIR" && go run -tags dev .) &

# Start Frontend
(cd "$REPO_ROOT" && node ./node_modules/vite/bin/vite.js --port "$FRONTEND_PORT") &

wait

