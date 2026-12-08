#!/usr/bin/env bash
# ============================================================================
# Sentinel — one-command offline start (Linux / WSL2)
#
# Loads the saved image archives (*.tar.gz that sit next to this script),
# normalizes their tags, and starts the matching stack with docker compose.
# The target machine needs Docker only — no registry or PyPI access.
#
# Usage:  ./run.sh [cpu|gpu-old|gpu-new]
#   (no argument = auto-detect: NVIDIA GPU with compute capability >= 7.5 ->
#    gpu-new, older NVIDIA cards -> gpu-old, no GPU -> cpu)
#
# Re-running the script is safe: already-loaded images are skipped and an
# already-running stack is left as-is.
# ============================================================================
set -euo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$DIR"

info() { printf '==> %s\n' "$*"; }
die()  { printf '\nERROR: %s\n\n' "$*" >&2; exit 1; }

case "${1:-}" in
    -h|--help)
        sed -n '2,15p' "$0" | sed 's/^# \{0,1\}//'
        exit 0
        ;;
esac

# --- 1. Which variant? -------------------------------------------------------
VARIANT="${1:-}"
if [ -z "$VARIANT" ]; then
    if command -v nvidia-smi >/dev/null 2>&1 && nvidia-smi >/dev/null 2>&1; then
        CC="$(nvidia-smi --query-gpu=compute_cap --format=csv,noheader | head -n1)"
        MAJOR="${CC%%.*}"; MINOR="${CC##*.}"
        NUM=$(( 10#${MAJOR:-0} * 10 + 10#${MINOR:-0} ))
        if [ "$NUM" -ge 75 ]; then VARIANT="gpu-new"; else VARIANT="gpu-old"; fi
        info "NVIDIA GPU detected (compute capability $CC) -> variant: $VARIANT"
    else
        VARIANT="cpu"
        info "No NVIDIA GPU detected -> variant: cpu"
    fi
else
    case "$VARIANT" in
        cpu|gpu-old|gpu-new) ;;
        *) die "unknown variant '$VARIANT' — expected one of: cpu, gpu-old, gpu-new (see $0 --help)" ;;
    esac
fi

case "$VARIANT" in
    cpu)     COMPOSE_FILE="docker-compose.yml";         EMBEDDER_TAR="sentinel-embedder-cpu.tar.gz" ;;
    gpu-old) COMPOSE_FILE="docker-compose.gpu-old.yml"; EMBEDDER_TAR="sentinel-embedder-gpu-old.tar.gz" ;;
    gpu-new) COMPOSE_FILE="docker-compose.gpu-new.yml"; EMBEDDER_TAR="sentinel-embedder-gpu-new.tar.gz" ;;
esac

# --- 2. Docker available? ----------------------------------------------------
command -v docker >/dev/null 2>&1 \
    || die "Docker is not installed (or not on PATH). Install it first: https://docs.docker.com/get-docker/"
docker info >/dev/null 2>&1 \
    || die "The Docker daemon is not running. Start it ('systemctl start docker', or open Docker Desktop) and re-run this script."

if docker compose version >/dev/null 2>&1; then
    COMPOSE="docker compose"
elif command -v docker-compose >/dev/null 2>&1; then
    COMPOSE="docker-compose"
else
    die "Neither the 'docker compose' plugin nor a standalone 'docker-compose' binary was found."
fi

# --- 3. GPU preflight ---------------------------------------------------------
if [ "$VARIANT" != "cpu" ]; then
    command -v nvidia-smi >/dev/null 2>&1 \
        || die "variant '$VARIANT' needs an NVIDIA driver, but nvidia-smi was not found."
    command -v nvidia-container-cli >/dev/null 2>&1 \
        || die "NVIDIA Container Toolkit is missing (nvidia-container-cli not found). Install it: https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/latest/install-guide.html"
fi

# --- 4. Load the image archives ------------------------------------------------
load_image() { # $1 = tar.gz file, $2 = canonical image name compose expects
    local tar="$1" img="$2" loaded size
    if docker image inspect "$img" >/dev/null 2>&1; then
        info "$img already present locally — skipping load of $tar"
        return 0
    fi
    [ -f "$tar" ] || tar="${tar%.gz}"   # fall back to an uncompressed .tar archive
    [ -f "$tar" ] || die "missing image archive: $DIR/$1 (all *.tar.gz files must sit next to this script)"
    size="$(du -h "$tar" | cut -f1)"
    info "Loading $tar ($size) — this can take a minute or two..."
    loaded="$(docker load -i "$tar" 2>/dev/null | sed -n 's/^Loaded image: //p' | head -n1)" \
        || die "'docker load' failed for $tar — is the archive intact?"
    [ -n "$loaded" ] || die "docker load reported no image from $tar — is the archive intact?"
    if [ "$loaded" != "$img" ]; then
        info "Tagging loaded image '$loaded' as '$img'"
        docker tag "$loaded" "$img"
    fi
}

info "Loading images for variant '$VARIANT' (db + api + embedder)..."
load_image pgvector16.tar.gz       pgvector/pgvector:pg16
load_image sentinel-api-cpu.tar.gz sentinel-api-cpu:latest
load_image "$EMBEDDER_TAR"         "sentinel-embedder-$VARIANT:latest"

# --- 5. Start the stack ---------------------------------------------------------
info "Starting the stack ($COMPOSE_FILE)..."
# NB: $COMPOSE is intentionally unquoted — it expands to two words ("docker compose").
$COMPOSE -f "$COMPOSE_FILE" up -d

# --- 6. Wait until healthy -------------------------------------------------------
health_ok() {
    if command -v curl >/dev/null 2>&1; then
        curl -sf http://localhost:8080/healthz >/dev/null 2>&1
    else
        wget -qO- http://localhost:8080/healthz >/dev/null 2>&1
    fi
}

info "Waiting for the app to become healthy (first start loads the model — up to ~3 min)..."
ok=0
for _ in $(seq 1 90); do
    if health_ok; then ok=1; break; fi
    sleep 2
done
if [ "$ok" -ne 1 ]; then
    $COMPOSE -f "$COMPOSE_FILE" ps || true
    die "the stack did not become healthy in time — inspect the logs: $COMPOSE -f $COMPOSE_FILE logs --tail=50"
fi

echo
echo "Sentinel is up:   http://localhost:8080"
echo "Health check:     curl -s localhost:8080/healthz        (api + embedder + db)"
if [ "$VARIANT" != "cpu" ]; then
    echo "GPU in use?      curl -s localhost:8001/healthz       (expect \"device\":\"cuda\")"
fi
echo
echo "The first account you create becomes the administrator."
echo "Stop later with:  $COMPOSE -f $COMPOSE_FILE down     (data stays in the sentinel-data + pg-data volumes)"
