#!/usr/bin/env bash
# Container smoke test for Sentinel: brings up the docker-compose stack (Go API + Python
# embedder sharing a data volume) and exercises the same product contract as e2e.sh over
# HTTP — bootstrap register -> login (cookie + CSRF) -> create case -> index 2 images ->
# text search -> image self-match (>0.95) -> ACL grant to a second officer -> ZIP download
# -> case deletion (files verified on the shared volume, embeddings in Postgres) -> local frontend.
#
# Usage: ./scripts/e2e_docker.sh          # starts the stack if needed, leaves it running
#        docker compose down -v           # stop + wipe test data for a clean re-run
set -euo pipefail
cd "$(dirname "$0")/.."

# Host python is used only for test-image generation + zip verification — any interpreter with PIL works.
PY="${PY:-$HOME/miniconda3/envs/clip_api/bin/python}"
API_PORT="${PORT:-8080}"
EMBED_PORT=8001
BASE="http://127.0.0.1:$API_PORT"

fail() { echo "FAIL: $*" >&2; exit 1; }

# Inspect the API-owned data volume from a throwaway container: the api image is scratch (no shell)
# and the embedder doesn't mount /data at all — it's stateless, vectors live in Postgres. The
# embedder image doubles as a python runtime for the checks; the named volume is resolved lazily
# so this works before/after `docker compose up`.
volcheck() {
  local vol
  vol="$(docker volume ls -q --filter name=sentinel-data | head -1)"
  [ -n "$vol" ] || { echo "sentinel-data volume not found (is the stack up?)" >&2; return 1; }
  docker run --rm -v "$vol":/data:ro sentinel-embedder-cpu python -c "$1"
}
# count a case's vectors in Postgres (the vector store)
dbcount() { docker compose exec -T db psql -U sentinel -tAc "SELECT count(*) FROM embeddings WHERE case_id='$1'"; }

echo "==> ensuring compose stack is up..."
if ! curl -sf "http://127.0.0.1:$API_PORT/healthz" >/dev/null 2>&1; then
  docker compose up -d --build
fi

# wait for the API (fast) and the embedder's model load (slow on first start)
for _ in $(seq 1 30); do curl -sf "$BASE/healthz" >/dev/null && break; sleep 1; done
curl -sf "$BASE/healthz" >/dev/null || fail "api never became healthy: $(docker compose logs api | tail -20)"
for _ in $(seq 1 180); do
  curl -sf "http://127.0.0.1:$EMBED_PORT/healthz" | grep -q '"model_loaded":true' && break
  sleep 5   # up to 15 min for weight load
done
curl -sf "http://127.0.0.1:$EMBED_PORT/healthz" | grep -q '"model_loaded":true' \
  || fail "embedder model never loaded: $(docker compose logs embedder | tail -20)"
echo "api:      $(curl -s "$BASE/healthz")"
echo "embedder: $(curl -s http://127.0.0.1:$EMBED_PORT/healthz)"

# a fresh volume is required for bootstrap registration
[ "$(curl -sf "$BASE/api/auth/status" | jq -r .registration_open)" = "true" ] \
  || fail "registration closed — run 'docker compose down -v' to wipe the test volume and retry"

WORK="$(mktemp -d)"
JAR_A="$WORK/a.cookies"; JAR_B="$WORK/b.cookies"
trap 'rm -rf "$WORK"' EXIT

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

# files on the shared volume + both vectors in Postgres must exist (checked via docker exec)
volcheck "import sys; sys.exit(0 if __import__('os').path.isfile('/data/cases/$CASE_ID/images/$ID_RED.png') else 1)" \
  || fail "red image file missing on shared volume"
[ "$(dbcount "$CASE_ID")" = "2" ] || fail "expected 2 embeddings for the case in Postgres, got $(dbcount "$CASE_ID")"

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

echo "==> case deletion cascades (DB rows + files on the shared volume + embeddings in Postgres)..."
CODE=$(curl -s -o /dev/null -w '%{http_code}' -b "$JAR_B" -H "X-CSRF-Token: $CSRF_B" \
  -X DELETE "$BASE/api/v1/cases/$CASE_ID")
[ "$CODE" = "403" ] || fail "viewer delete -> $CODE, want 403 (owner only)"

CODE=$(curl -s -o /dev/null -w '%{http_code}' -b "$JAR_A" -H "X-CSRF-Token: $CSRF" \
  -X DELETE "$BASE/api/v1/cases/$CASE_ID")
[ "$CODE" = "200" ] || fail "owner delete -> $CODE"

volcheck "import sys; sys.exit(0 if not __import__('os').path.exists('/data/cases/$CASE_ID') else 1)" \
  || fail "case dir still on shared volume after delete"
[ "$(dbcount "$CASE_ID")" = "0" ] || fail "embeddings still present in Postgres after delete: $(dbcount "$CASE_ID")"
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

echo "DOCKER E2E PASS (self-match id=$TOP_ID score=$SCORE, case $CASE_ID deleted cleanly)"
echo "stack left running: api http://127.0.0.1:$API_PORT  embedder http://127.0.0.1:$EMBED_PORT"
