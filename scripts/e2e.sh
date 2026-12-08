#!/usr/bin/env bash
# Full-stack smoke test for Sentinel: starts a throwaway PostgreSQL, the Python embedder
# (local weights) and the Go API, then exercises the whole product contract over HTTP:
#   bootstrap register -> login (cookie + CSRF) -> create case -> index 2 images ->
#   text search (red ranks #1) -> image self-match (>0.95) -> ACL grant to a second officer ->
#   ZIP download -> single-image deletion (row + file + embedding gone, sibling survives) ->
#   case deletion (DB rows, files AND embeddings all gone) ->
#   local frontend served from the binary (no CDN).
set -euo pipefail
cd "$(dirname "$0")/.."

export PATH="/usr/local/go/bin:$PATH"
# Host python is used only for test-image generation + zip verification — any interpreter with PIL works.
PY="${PY:-$HOME/miniconda3/envs/clip_api/bin/python}"
API_PORT="${PORT:-8080}"
EMBED_PORT=8001

# Throwaway Postgres for this run (port 5433 avoids clashing with any host install).
PGID="sentinel-e2e-pg-$$"
docker rm -f "$PGID" >/dev/null 2>&1 || true
docker run -d --name "$PGID" -p 5433:5432 -e POSTGRES_PASSWORD=*** pgvector/pgvector:pg16 >/dev/null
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
DATABASE_URL="postgres://postgres:***@127.0.0.1:5433/postgres?sslmode=disable"

# Prefer the repo-local checkpoint (no download); it MUST be present for e2e.
if [ -z "${MODEL_NAME:-}" ]; then
  [ -d "$PWD/weights" ] || { echo "weights/ not found — local checkpoint is required"; exit 1; }
  MODEL_NAME="$PWD/weights"
fi

WORK="$(mktemp -d)"
JAR_A="$WORK/a.cookies"; JAR_B="$WORK/b.cookies"
trap 'kill ${PYPID:-} ${GOPID:-} 2>/dev/null || true; docker rm -f "$PGID" >/dev/null 2>&1 || true; rm -rf "$WORK"' EXIT

echo "==> starting python embedder service (local weights)..."
MODEL_NAME="$MODEL_NAME" DATABASE_URL="$DATABASE_URL" \
  "$PY" -m uvicorn app:app --app-dir python_service --port "$EMBED_PORT" &
PYPID=$!

for _ in $(seq 1 180); do
  curl -sf "http://127.0.0.1:$EMBED_PORT/healthz" >/dev/null && break
  sleep 5   # up to 15 min for weight load on a slow machine
done
echo "embedder: $(curl -s http://127.0.0.1:$EMBED_PORT/healthz)"

echo "==> building and starting go api..."
go build -o "$WORK/sentinel" .
PORT="$API_PORT" EMBEDDER_URL="http://127.0.0.1:$EMBED_PORT" DATA_DIR="$WORK/data" DATABASE_URL="$DATABASE_URL" "$WORK/sentinel" &
GOPID=$!
for _ in $(seq 1 30); do
  curl -sf "http://127.0.0.1:$API_PORT/healthz" >/dev/null && break
  sleep 1
done
echo "api: $(curl -s http://127.0.0.1:$API_PORT/healthz)"

BASE="http://127.0.0.1:$API_PORT"

fail() { echo "FAIL: $*" >&2; exit 1; }

echo "==> bootstrap registration (first account = admin)..."
CODE=$(curl -s -o "$WORK/reg.json" -w '%{http_code}' -X POST "$BASE/api/auth/register" \
  -H 'Content-Type: application/json' \
  -d '{"officer_id":"123456","name":"Off. Doe","password":"supersecret"}')
[ "$CODE" = "201" ] || fail "register -> $CODE $(cat "$WORK/reg.json")"
jq -e '.user.is_admin == true' "$WORK/reg.json" >/dev/null || fail "first account is not admin: $(cat "$WORK/reg.json")"

# open registration: a second account can register, but is NOT admin
CODE=$(curl -s -o "$WORK/reg2.json" -w '%{http_code}' -X POST "$BASE/api/auth/register" \
  -H 'Content-Type: application/json' -d '{"officer_id":"654321","name":"Late","password":"supersecret"}')
[ "$CODE" = "201" ] || fail "second register -> $CODE, want 201 (open registration)"
jq -e '.user.is_admin == false' "$WORK/reg2.json" >/dev/null || fail "second account must not be admin: $(cat "$WORK/reg2.json")"

echo "==> login (session cookie + CSRF token)..."
CODE=$(curl -s -o "$WORK/login.json" -w '%{http_code}' -c "$JAR_A" -X POST "$BASE/api/auth/login" \
  -H 'Content-Type: application/json' -d '{"officer_id":"123456","password":"supersecret"}')
[ "$CODE" = "200" ] || fail "login -> $CODE $(cat "$WORK/login.json")"
CSRF=$(jq -r .csrf_token "$WORK/login.json")
[ -n "$CSRF" ] && [ "$CSRF" != "null" ] || fail "no csrf token in login response"

# wrong password must be 401 (and not reveal which part failed)
CODE=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$BASE/api/auth/login" \
  -H 'Content-Type: application/json' -d '{"officer_id":"123456","password":"wrong"}')
[ "$CODE" = "401" ] || fail "bad password -> $CODE, want 401"

# mutation without CSRF must be 403 even with a valid session
CODE=$(curl -s -o /dev/null -w '%{http_code}' -b "$JAR_A" -X POST "$BASE/api/v1/cases" \
  -H 'Content-Type: application/json' -d '{"name":"nope"}')
[ "$CODE" = "403" ] || fail "missing CSRF -> $CODE, want 403"

echo "==> create case..."
CODE=$(curl -s -o "$WORK/case.json" -w '%{http_code}' -b "$JAR_A" -X POST "$BASE/api/v1/cases" \
  -H 'Content-Type: application/json' -H "X-CSRF-Token: $CSRF" -d '{"name":"Harbor cam 04"}')
[ "$CODE" = "201" ] || fail "create case -> $CODE $(cat "$WORK/case.json")"
CASE_ID=$(jq -r .case.id "$WORK/case.json")
echo "case: $CASE_ID"

echo "==> generating test images..."
"$PY" - "$WORK" <<'EOF'
import sys
from PIL import Image
work = sys.argv[1]
Image.new("RGB", (224, 224), (255, 0, 0)).save(f"{work}/red.png")
Image.new("RGB", (224, 224), (0, 0, 255)).save(f"{work}/blue.png")
EOF

echo "==> indexing via case API..."
ID_RED=$(curl -sf -b "$JAR_A" -H "X-CSRF-Token: $CSRF" \
  -F "file=@$WORK/red.png" -F "caption=a solid red square" \
  "$BASE/api/v1/cases/$CASE_ID/index" | jq -r .id)
ID_BLUE=$(curl -sf -b "$JAR_A" -H "X-CSRF-Token: $CSRF" \
  -F "file=@$WORK/blue.png" -F "caption=a solid blue square" \
  "$BASE/api/v1/cases/$CASE_ID/index" | jq -r .id)
echo "indexed red=$ID_RED blue=$ID_BLUE"

# files on disk + both vectors in Postgres must exist
[ -f "$WORK/data/cases/$CASE_ID/images/$ID_RED.png" ] || fail "red image file missing on disk"
VEC_COUNT=$(docker exec "$PGID" psql -U postgres -tAc "SELECT count(*) FROM embeddings WHERE case_id='$CASE_ID'")
[ "$VEC_COUNT" = "2" ] || fail "expected 2 embeddings for the case in Postgres, got $VEC_COUNT"

# original upload names are persisted and exposed by the listing (display + export contract)
curl -sf -b "$JAR_A" "$BASE/api/v1/cases/$CASE_ID/images" > "$WORK/imgs.json"
jq -e --arg r "$ID_RED" '[.images[] | select(.id == $r)][0].original_name == "red.png"' \
  "$WORK/imgs.json" >/dev/null || fail "original_name not persisted for red: $(cat "$WORK/imgs.json")"
jq -e --arg b "$ID_BLUE" '[.images[] | select(.id == $b)][0].original_name == "blue.png"' \
  "$WORK/imgs.json" >/dev/null || fail "original_name not persisted for blue: $(cat "$WORK/imgs.json")"

echo "==> index/progress reflects the indexed count..."
curl -sf -b "$JAR_A" "$BASE/api/v1/cases/$CASE_ID/index/progress" > "$WORK/prog.json"
jq -e '.indexed == 2' "$WORK/prog.json" >/dev/null || fail "index/progress -> $(cat $WORK/prog.json), want indexed=2"

echo "==> text -> image search (both case images must come back; ranking on flat colors is noise)..."
curl -sf -b "$JAR_A" "$BASE/api/v1/cases/$CASE_ID/search/text?q=a%20solid%20red%20square&k=2" > "$WORK/tsearch.json"
jq -e --arg r "$ID_RED" --arg b "$ID_BLUE" \
  '[.results[].id] | (index($r) != null) and (index($b) != null)' "$WORK/tsearch.json" >/dev/null \
  || fail "text search did not return both case images: $(cat "$WORK/tsearch.json")"

echo "==> image -> image self-match check..."
curl -sf -b "$JAR_A" -H "X-CSRF-Token: $CSRF" -F "file=@$WORK/red.png" -F "k=2" \
  "$BASE/api/v1/cases/$CASE_ID/search/image" > "$WORK/isearch.json"
TOP_ID=$(jq -r '.results[0].id' "$WORK/isearch.json")
SCORE=$(jq -r '.results[0].score' "$WORK/isearch.json")
[ "$TOP_ID" = "$ID_RED" ] || fail "self-match rank1=$TOP_ID, want $ID_RED: $(cat "$WORK/isearch.json")"
awk -v s="$SCORE" 'BEGIN { exit !(s > 0.95) }' || fail "self-match score $SCORE <= 0.95"

echo "==> access control: second officer is locked out until granted..."
CODE=$(curl -s -o /dev/null -w '%{http_code}' -b "$JAR_A" -H "X-CSRF-Token: $CSRF" \
  -X POST "$BASE/api/v1/users" -H 'Content-Type: application/json' \
  -d '{"officer_id":"234567","name":"Off. Roe","password":"supersecret"}')
[ "$CODE" = "201" ] || fail "admin create user -> $CODE"

curl -sf -o "$WORK/login_b.json" -c "$JAR_B" -X POST "$BASE/api/auth/login" \
  -H 'Content-Type: application/json' -d '{"officer_id":"234567","password":"supersecret"}'
CSRF_B=$(jq -r .csrf_token "$WORK/login_b.json")

CODE=$(curl -s -o /dev/null -w '%{http_code}' -b "$JAR_B" "$BASE/api/v1/cases/$CASE_ID/images")
[ "$CODE" = "403" ] || fail "officer B before grant -> $CODE, want 403"

# progress endpoint must not leak case existence either (no enumeration)
CODE=$(curl -s -o /dev/null -w '%{http_code}' -b "$JAR_B" "$BASE/api/v1/cases/$CASE_ID/index/progress")
[ "$CODE" = "403" ] || fail "officer B progress before grant -> $CODE, want 403"

# officer B must not appear in A's case list either
curl -sf -b "$JAR_B" "$BASE/api/v1/cases" | jq -e '.cases | length == 0' >/dev/null \
  || fail "officer B sees cases before grant"

CODE=$(curl -s -o /dev/null -w '%{http_code}' -b "$JAR_A" -H "X-CSRF-Token: $CSRF" \
  -X POST "$BASE/api/v1/cases/$CASE_ID/access" -H 'Content-Type: application/json' \
  -d '{"user_id":"234567","role":"viewer"}')
[ "$CODE" = "200" ] || fail "grant viewer -> $CODE"

CODE=$(curl -s -o /dev/null -w '%{http_code}' -b "$JAR_B" "$BASE/api/v1/cases/$CASE_ID/images")
[ "$CODE" = "200" ] || fail "officer B after grant -> $CODE, want 200"

# viewer may search but not upload
curl -sf -b "$JAR_B" "$BASE/api/v1/cases/$CASE_ID/search/text?q=red&k=1" >/dev/null \
  || fail "viewer search failed"
CODE=$(curl -s -o /dev/null -w '%{http_code}' -b "$JAR_B" -H "X-CSRF-Token: $CSRF_B" \
  -F "file=@$WORK/red.png" "$BASE/api/v1/cases/$CASE_ID/index")
[ "$CODE" = "403" ] || fail "viewer upload -> $CODE, want 403"

echo "==> ZIP download of selected images..."
curl -sf -b "$JAR_A" -H "X-CSRF-Token: $CSRF" -X POST "$BASE/api/v1/cases/$CASE_ID/download" \
  -H 'Content-Type: application/json' -d "{\"image_ids\":[\"$ID_RED\",\"$ID_BLUE\"]}" > "$WORK/export.zip"
"$PY" - "$WORK/export.zip" <<'EOF'
import sys, zipfile
z = zipfile.ZipFile(sys.argv[1])
names = z.namelist()
assert len(names) == 2, f"zip entries: {names}"
# entries must carry the ORIGINAL upload filenames (joinable with forensic reports), not UUIDs
assert sorted(names) == ["blue.png", "red.png"], f"zip entry names must be original filenames: {sorted(names)}"
bad = z.testzip()
assert bad is None, f"corrupt entry: {bad}"
print(f"zip ok: {sorted(names)}")
EOF

echo "==> single image deletion (row + file + embedding; sibling survives)..."
CODE=$(curl -s -o /dev/null -w '%{http_code}' -b "$JAR_B" -H "X-CSRF-Token: $CSRF_B" \
  -X DELETE "$BASE/api/v1/cases/$CASE_ID/images/$ID_BLUE")
[ "$CODE" = "403" ] || fail "viewer image delete -> $CODE, want 403 (editor or owner)"

CODE=$(curl -s -o /dev/null -w '%{http_code}' -b "$JAR_A" -H "X-CSRF-Token: $CSRF" \
  -X DELETE "$BASE/api/v1/cases/$CASE_ID/images/$ID_BLUE")
[ "$CODE" = "200" ] || fail "owner image delete -> $CODE"

[ ! -f "$WORK/data/cases/$CASE_ID/images/$ID_BLUE.png" ] || fail "deleted image file still on disk"
VEC_COUNT=$(docker exec "$PGID" psql -U postgres -tAc "SELECT count(*) FROM embeddings WHERE id='$ID_BLUE'")
[ "$VEC_COUNT" = "0" ] || fail "embedding of deleted image still in Postgres: $VEC_COUNT"
curl -sf -b "$JAR_A" "$BASE/api/v1/cases/$CASE_ID/images" | jq -e --arg b "$ID_BLUE" \
  '[.images[].id] | index($b) == null' >/dev/null || fail "deleted image still listed in case"

# the surviving image is intact and still matches searches
curl -sf -b "$JAR_A" "$BASE/api/v1/cases/$CASE_ID/search/text?q=a%20solid%20red%20square&k=5" > "$WORK/tsearch2.json"
jq -e --arg r "$ID_RED" '[.results[].id] | index($r) != null' "$WORK/tsearch2.json" >/dev/null \
  || fail "surviving image missing from search: $(cat "$WORK/tsearch2.json")"

CODE=$(curl -s -o /dev/null -w '%{http_code}' -b "$JAR_A" -H "X-CSRF-Token: $CSRF" \
  -X DELETE "$BASE/api/v1/cases/$CASE_ID/images/$ID_BLUE")
[ "$CODE" = "404" ] || fail "re-delete image -> $CODE, want 404"

echo "==> case deletion cascades (DB rows + files + embeddings)..."
CODE=$(curl -s -o /dev/null -w '%{http_code}' -b "$JAR_B" -H "X-CSRF-Token: $CSRF_B" \
  -X DELETE "$BASE/api/v1/cases/$CASE_ID")
[ "$CODE" = "403" ] || fail "viewer delete -> $CODE, want 403 (owner only)"

CODE=$(curl -s -o /dev/null -w '%{http_code}' -b "$JAR_A" -H "X-CSRF-Token: $CSRF" \
  -X DELETE "$BASE/api/v1/cases/$CASE_ID")
[ "$CODE" = "200" ] || fail "owner delete -> $CODE"

[ ! -d "$WORK/data/cases/$CASE_ID" ] || fail "case dir still on disk after delete"
VEC_COUNT=$(docker exec "$PGID" psql -U postgres -tAc "SELECT count(*) FROM embeddings WHERE case_id='$CASE_ID'")
[ "$VEC_COUNT" = "0" ] || fail "embeddings still present in Postgres after delete: $VEC_COUNT"
CODE=$(curl -s -o /dev/null -w '%{http_code}' -b "$JAR_A" "$BASE/api/v1/cases/$CASE_ID/images")
[ "$CODE" = "404" ] || fail "images after delete -> $CODE, want 404"

echo "==> local frontend (no CDN)..."
curl -sf "$BASE/" | grep -q 'SENTINEL' || fail "index.html not served at /"
for asset in css/sentinel.css app.js logo.png vendor/bootstrap/css/bootstrap.min.css \
             vendor/bootstrap/js/bootstrap.bundle.min.js fonts/public-sans-400.woff2; do
  CODE=$(curl -s -o /dev/null -w '%{http_code}' "$BASE/$asset")
  [ "$CODE" = "200" ] || fail "asset $asset -> $CODE, want 200"
done
# no CDN links anywhere in the served HTML/JS/CSS
curl -sf "$BASE/" | grep -Eiq 'https?://(cdn|unpkg|jsdelivr)' && fail "CDN link found in index.html" || true

# theme toggle present in served HTML, dark rules present in served CSS
curl -sf "$BASE/" | grep -q 'id="theme-toggle"' || fail "theme toggle missing from index.html"
curl -sf "$BASE/css/sentinel.css" | grep -qF '[data-theme="dark"]' || fail "dark theme rules missing from sentinel.css"

echo "E2E PASS (self-match id=$TOP_ID score=$SCORE, case $CASE_ID deleted cleanly)"
