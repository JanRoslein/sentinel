#!/usr/bin/env bash
# Build all Sentinel deployment variants and save them as offline image archives in the repo root.
#
# One archive per image (*.tar.gz) — run.sh / run.bat on the target machine load exactly the
# three their variant needs (db + api + embedder):
#   pgvector16.tar.gz               -> pgvector/pgvector:pg16  (the db service's image; pulled, not built)
#   sentinel-api-cpu.tar.gz         -> sentinel-api-cpu        (shared by all variants)
#   sentinel-embedder-cpu.tar.gz    -> CPU embedder            (torch 2.14.1+cpu)
#   sentinel-embedder-gpu-old.tar.gz-> CUDA 12.6 embedder      (Maxwell..Hopper, sm_50..sm_90)
#   sentinel-embedder-gpu-new.tar.gz-> CUDA 13.0 embedder      (Turing..Blackwell, sm_75..sm_120)
# Plus images.sha256 so the offline machine can verify transfer integrity: sha256sum -c images.sha256
#
# Usage: scripts/build-offline-images.sh [output-dir]     (default: repo root)
set -euo pipefail
cd "$(dirname "$0")/.."

OUT_DIR="${1:-.}"
mkdir -p "$OUT_DIR"

echo "==> Building images (pulls base layers and pip wheels — needs network)"
docker build -f Dockerfile.api              -t sentinel-api-cpu .
docker build -f Dockerfile.embedder         -t sentinel-embedder-cpu .
docker build -f Dockerfile.embedder.gpu-old -t sentinel-embedder-gpu-old .
docker build -f Dockerfile.embedder.gpu-new -t sentinel-embedder-gpu-new .
# The compose files reference this exact tag for the db service — make sure it is present locally.
docker pull pgvector/pgvector:pg16

save_image() { # $1 = image name, $2 = archive base name (no extension)
  echo "==> Saving $OUT_DIR/$2.tar.gz ($1)"
  docker save "$1" | gzip -c > "$OUT_DIR/$2.tar.gz"
}
save_image pgvector/pgvector:pg16    pgvector16
save_image sentinel-api-cpu          sentinel-api-cpu
save_image sentinel-embedder-cpu     sentinel-embedder-cpu
save_image sentinel-embedder-gpu-old sentinel-embedder-gpu-old
save_image sentinel-embedder-gpu-new sentinel-embedder-gpu-new

# Checksums for the offline machine: sha256sum -c images.sha256
(cd "$OUT_DIR" && sha256sum *.tar.gz > images.sha256)

echo "==> Done:"
ls -lh "$OUT_DIR"/*.tar.gz "$OUT_DIR/images.sha256"
cat <<EOF

Offline deployment (no network needed on the target machine):
  copy this directory (compose files + run.sh/run.bat + the archives for your variant), then:
    ./run.sh            # Linux/WSL — auto-detects CPU vs GPU variant
    run.bat             # Windows (Docker Desktop)
EOF
