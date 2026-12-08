#!/usr/bin/env bash
# Start a throwaway Postgres, run the given command with SENTINEL_TEST_DSN set, tear down.
# Usage: ./scripts/test_db.sh go test ./internal/store/ -v
set -euo pipefail
cd "$(dirname "$0")/.."
export PATH="/usr/local/go/bin:$PATH"
PGID="sentinel-pg-test-$$"
docker rm -f "$PGID" >/dev/null 2>&1 || true
# pgvector image: the vector store tests (python_service/tests/test_pgstore.py) need the
# extension; harmless for the Go store tests.
docker run -d --name "$PGID" -p 5433:5432 -e POSTGRES_PASSWORD=*** pgvector/pgvector:pg16 >/dev/null
trap 'docker rm -f "$PGID" >/dev/null 2>&1 || true' EXIT
for _ in $(seq 1 30); do
  docker exec "$PGID" pg_isready -U postgres >/dev/null 2>&1 && break
  sleep 1
done
# The single final probe can fail transiently on hosts whose Docker userland port proxy
# resets connections (the loop above already saw one success) — confirm with retries.
for _ in $(seq 1 5); do
  docker exec "$PGID" pg_isready -U postgres >/dev/null 2>&1 && break
  sleep 1
done
docker exec "$PGID" pg_isready -U postgres >/dev/null || { echo "postgres never became ready"; exit 1; }
docker exec "$PGID" psql -U postgres -qc "CREATE EXTENSION IF NOT EXISTS vector"
export SENTINEL_TEST_DSN="postgres://postgres:***@127.0.0.1:5433/postgres?sslmode=disable"
echo "test db ready: $SENTINEL_TEST_DSN"
# Run (not exec) so the EXIT trap tears the container down even when the command fails.
"$@"
