# API Contract

Two HTTP services. **Sentinel** (Go, :8080) — the authenticated product API plus the local
single-page frontend served from the same binary (all assets embedded, no CDN). **Embedder**
(Python/FastAPI, :8001) — internal per-case SigLIP(-2) embedding service backed by pgvector.

Scores are cosine similarity in [-1, 1]. Search `k` is an integer 1..500, default 5
(top-N / bottom-N false-positive review is capped at 500). Single-image uploads are capped
at 64 MiB; ZIP exports at 5000 images.

Backpressure: both layers shed overload with **503 + `Retry-After`** instead of queueing
without bound — the Go API caps concurrent upstream calls (default 32), and the Python
service caps concurrent model forward passes (default = CPU core count) with a bounded
wait before rejecting. Clients should retry on 503 after the given delay.

## Security model

- **Identity**: officers log in with their 6-digit personal ID (`officer_id`) + password.
  Passwords are hashed with **argon2id** (m=64 MiB, t=3, p=4, random 16-byte salt) and stored
  as PHC strings; only the hash ever leaves the hashing step. Login failures return a uniform
  401 — unknown ID and wrong password are indistinguishable.
- **Registration is open** (trusted internal network): any officer can create an account at
  `/api/auth/register` without approval. The very first account becomes the administrator;
  later accounts are plain officers. An account alone grants no case access — per-case ACLs
  below still apply. Admin provisioning (`/api/v1/users`) remains available for controlled
  onboarding.
- **Rate limiting** (in-memory, per api process): login allows at most 5 failed attempts per
  officer ID within a rolling 15-minute window; registration has one global window of the same
  size (failed attempts only — successful signups never count). Beyond that: **429 + `Retry-After: 60`**.
- **Sessions**: login mints a 256-bit bearer token delivered in an `HttpOnly`, `SameSite=Lax`
  cookie (`sentinel_session`). The DB stores only its sha256; sessions expire after 12 h and
  are removed lazily on first use. Set env `COOKIE_SECURE=1` behind TLS to mark the cookie
  `Secure` (plain-HTTP internal deployments leave it unset, where Secure would break delivery).
- **CSRF**: every state-changing request (POST/PUT/PATCH/DELETE) must send the session's CSRF
  secret in the `X-CSRF-Token` header (double-submit pattern — the secret is returned at login
  / via `/api/auth/me` and never travels in a cookie). Mismatch → 403. GET/HEAD/OPTIONS are exempt.
- **API tokens** (external pipelines): officers can mint bearer tokens (`/api/v1/tokens`). The
  raw 64-hex value is returned exactly once, at creation; only its sha256 is stored. Requests
  authenticated with `Authorization: Bearer <token>` skip the cookie and CSRF entirely — the
  header IS the credential (a leaked token = that officer's role until revoked).
- **Access control**: every case endpoint checks the caller's effective role against PostgreSQL
  ACLs: `owner > editor > viewer`. A user has access if they own the case, hold a direct grant, or
  belong to a group that holds a share. Roles: owner = manage sharing + delete; editor = upload;
  viewer = search/browse/download. Group creators are auto-added as members; only group owners
  manage membership. Case ids must be lowercase UUIDs — malformed `:id` values (including
  traversal payloads) get a clean **400** before any handler, DB or filesystem access.
- **Response headers**: every response carries a strict Content-Security-Policy
  (`default-src 'self'; img-src 'self' data: blob:; style-src 'self'; script-src 'self';
  connect-src 'self'; base-uri 'none'; frame-ancestors 'none'`); JSON responses are gzipped for
  clients that accept it (raw image bytes and ZIP downloads excluded); vendored assets/fonts
  serve `Cache-Control: public, max-age=31536000, immutable`, the HTML shell serves `no-cache`.

## Public endpoints (no session)

### GET /healthz
200 → `{"status":"ok","embedder":"up"|"down","db":"up"|"down"}` — probes the Python service's
own `/healthz` and pings PostgreSQL, each with a 2-second timeout.

### GET /api/auth/status
200 → `{"registration_open":true|false}` — true while no account exists yet (i.e. the next
registration will create the administrator). Registration itself stays open regardless; the SPA
uses this only to default to the Create-account tab on a fresh deployment.

### POST /api/auth/login
`{"officer_id":"123456","password":"..."}`
- 200 → sets the session cookie; body `{"user":{"id","name","is_admin"},"csrf_token":"<64-hex>"}`
- 400 → malformed JSON · 401 → invalid officer ID or password (uniform)
- 429 + `Retry-After: 60` → more than 5 failed attempts for this officer ID within 15 minutes

### POST /api/auth/register — open registration
`{"officer_id":"123456","name":"Off. Doe","password":"min 8 chars"}`
- 201 → `{"user":{...,"is_admin":true|false}}` — the first account becomes the administrator;
  later accounts are plain officers (no approval needed on this trusted internal network)
- 400 → bad officer ID (must be exactly 6 digits) / empty name / short password
- 409 → officer ID already registered
- 429 + `Retry-After: 60` → more than 5 failed registration attempts within 15 minutes (global)

## Authenticated endpoints (session cookie + X-CSRF-Token on mutations — or a bearer API token, which needs neither)

### GET /api/auth/me
200 → `{"user":{...},"csrf_token":"..."}` — session recovery after page reload.

### POST /api/auth/logout
Deletes the session row, clears the cookie. 200 → `{"ok":true}`.

### Runtime configuration

| Method & path | Role | Notes |
|---|---|---|
| GET `/api/v1/config` | any logged-in user | `{"max_upload_bytes":67108864,"supported_extensions":[...],"result_dom_limit":500,"result_limit":500}`; `max_upload_bytes` is server-authoritative `maxUploadBytes`, also mirrored by frontend `MAX_UPLOAD_BYTES` only as a pre-check/fallback and rendered limit source |

### Cases

| Method & path | Role | Notes |
|---|---|---|
| GET `/api/v1/cases` | any logged-in user | cases the caller can access: `[{"id","name","owner_id","created_at","image_count","role"}]` newest first |
| POST `/api/v1/cases` `{"name"}` | — (creator becomes owner) | 201 → `{"case":{...}}`; id is a server-generated UUID (case dirs never mix) |
| DELETE `/api/v1/cases/:id` | **owner** | cascades: the case's vectors in Postgres (Python), image files on disk, all DB rows (images/jobs/ACLs). 200 → `{"deleted":"<uuid>"}`; 403 non-owner; 404 unknown case. Embedder cleanup is best-effort — deletion succeeds even if the embedder is down (orphaned embedding rows are inert) |

### Images & indexing

**Filenames.** Every image has two names: `filename` — the stable on-disk name
(`<uuid><ext>` under `data/cases/<case>/images/`, used as the vector id) and
`original_name` — the uploaded file's original filename, persisted for display and export.
Use `original_name` when showing images to users or joining exports back to forensic reports;
it is empty (`""`) only for rows created before it existed (legacy data).

| Method & path | Role | Notes |
|---|---|---|
| GET `/api/v1/cases/:id/images` | viewer+ | `[{"id","case_id","filename","original_name","caption","status","created_at"}]` newest first |
| GET `/api/v1/cases/:id/index/progress` | viewer+ | `{"indexed":<n>}` — how many images are currently indexed in the case (`status='indexed'`). The SPA polls it while an upload batch runs to drive its progress bar; external pipelines can use it to check ingest status. 403 without access (no case enumeration) |
| DELETE `/api/v1/cases/:id/images/:imgId` | **editor+** | removes one indexed image: its embedding vector and `images` row in a single Postgres transaction, then the file on disk. 200 → `{"deleted":"<uuid>"}`; 403 viewer/stranger; 404 unknown id or id belonging to another case (no enumeration) |
| POST `/api/v1/cases/:id/index` | **editor+** | multipart `file` (jpg/jpeg/png/webp/bmp/tiff, ≤64 MiB) + optional `caption`. Go generates the vector id (UUID), stores `<uuid><ext>` under `data/cases/<case>/images/`, indexes it, records the row. 201 → `{"id","filename","original_name","caption"}` — here `filename` is the original upload name (same value as `original_name`); on embedder failure the file is removed and no row is written |
| GET `/api/v1/cases/:id/images/:imgId/file` | viewer+ | original raw image bytes (lightbox + downloads); path-escape guarded. The URL ends in the stored UUID name — clients that save a single image should use the `original_name` from the listing as the saved filename. Immutable per-case images use private cache + `ETag`; permissions are checked per request |
| GET `/api/v1/cases/:id/images/:imgId/thumbnail?w=320` | viewer+ | cached generated JPEG preview; `w=320` (default) or `w=640`. Aspect ratio is preserved, transparency is composited onto white, no upscaling; `srcset/sizes` are used by the SPA. Originals aren’t modified. Generated files are `<data>/cases/<id>/thumbnails/`, created atomically; per-case ACLs + path containment are checked. Private immutable cache + `ETag`; previews are removed with the image/case. `422 thumbnail unavailable` doesn’t destroy originals. Source JPG/JPEG/PNG/WEBP/BMP/TIFF; pixel/decompression safety applies; clients can fall back to local unavailable placeholder. Original remains `/file` for lightbox/download |

### Search (case-scoped — results never cross cases)

| Method & path | Role | Notes |
|---|---|---|
| GET `/api/v1/cases/:id/search/text?q=<text>&k=5` | viewer+ | 200 → `{"query","results":[{"id","score","caption","case_id"}]}` sorted score-desc; 400 if `q` missing or k∉1..500 |
| POST `/api/v1/cases/:id/search/image` | viewer+ | multipart `file` + optional `k`; same response shape (no `query`) |

Both accept an optional comma-separated `cases=<uuid>,<uuid>,…` query/form param to search a
multi-case set (the path `:id` is the primary and joins when not listed); every case in the set
must be known and grant the caller at least viewer. Results carry their owning `case_id`.

Both also accept optional `scope=all`. `k` remains integer output N (1..500), but retrieval is
not prefiltered to the highest-scoring `k`: each case contributes its complete ranked list,
fetched up to `exportCap` (20,000 per case), so the caller can apply a score cutoff and choose
global Top-N / Bottom-N across the full retrieved pool. The server does not truncate `scope=all`
responses to `k`. Calls without `scope=all` retain legacy server-side top-k retrieval. The SPA
uses `scope=all`, applies `k` itself after score-cutoff filtering, and renders at most 500
matching cards.

SPA **Top N** keeps N highest scores among `score >= cutoff`, ordered highest first. SPA
**Bottom N** keeps N lowest scores among `score >= cutoff`, ordered lowest first, for borderline
false-positive review. As the Bottom N cutoff moves towards positive scores, weak results leave
the matching pool and the next lowest-scoring matching images enter N. Score cutoffs remain in
cosine range −1…1; output N remains independently 1–500.

### Downloads

POST `/api/v1/cases/:id/download` — `{"image_ids":["...", ...]}` (≤5000).
Streams a ZIP of the requested images; ids from other cases or with status ≠ indexed are
silently dropped. 200 → `application/zip` · 400 empty/too many · 404 nothing downloadable.

#### Full-scan threshold exports (the SPA's "Download ≥ cutoff"; API `ge=0|1`)

| Method & path | Role | Notes |
|---|---|---|
| GET `/api/v1/cases/:id/export/text?q=<text>&cutoff=<float>&ge=<0\|1>` | viewer+ | `ge` defaults to 1 (keep `score ≥ cutoff`; external callers may pass `ge=0` for `score ≤ cutoff`). The SPA uses `ge=1`; **Bottom N** only changes which matching results fill N in its displayed review, not this full matching export. Full-scan: the embedder is asked for the case's **entire** ranked list (fetch = indexed count, capped at 20000) and every image on the selected side of the threshold is zipped — **not** limited to the client's display window (`k` ≤ 500). 200 → `application/zip` + `X-Export-Count` (matched image count); 400 missing `q`; 404 nothing matching the selected cutoff direction |
| POST `/api/v1/cases/:id/export/image?cutoff=<float>&ge=<0\|1>` | viewer+ | multipart `file` + `cutoff` (+ optional `ge`); image-to-image twin of the text export — same full-scan + threshold semantics |

Both accept `cases=<uuid>,…` like the search endpoints (multi-case fan-out).

**Entry naming.** Each ZIP entry is named by the image's `original_name`, so exported files
join back to forensic reports by filename. Names are deduplicated case-insensitively within
one export (Windows extraction is case-insensitive): a repeated name gets a `" (2)"` suffix
before its extension (`photo.png`, `photo (2).png`). Legacy images without an original name
fall back to their stored `<uuid><ext>` name.

### Sharing (owner only)

| Method & path | Body / query | Effect |
|---|---|---|
| GET `/api/v1/cases/:id/access` | — | `{"members":[{"user_id","name","role"}],"group_shares":[{"group_id","name","role"}]}` |
| POST `/api/v1/cases/:id/access` | exactly one of `user_id` / `group_id` + `role` ∈ {editor, viewer} | grant (upserts role); 400 unknown officer ID / group / bad role |
| DELETE `/api/v1/cases/:id/access?user_id=…` or `?group_id=…` | — | revoke; exactly one param required |

### Groups

| Method & path | Role | Notes |
|---|---|---|
| GET `/api/v1/groups` | any logged-in user | groups the caller belongs to, with members: `[{"id","name","owner_id","created_at","members":[{"id","name"}]}]` |
| POST `/api/v1/groups` `{"name"}` | — (creator = owner + auto member) | 201 → `{"group":{...}}` |
| POST `/api/v1/groups/:id/members` `{"user_id"}` | **group owner** | add member; 403 non-owner · 400 unknown officer ID |
| DELETE `/api/v1/groups/:id/members/:userId` | **group owner** | remove member |

### Officer provisioning (admin only)

| Method & path | Notes |
|---|---|
| GET `/api/v1/users` | all accounts `{"users":[{"id","name","is_admin","created_at"}]}` — password material never serialized |
| POST `/api/v1/users` `{"officer_id","name","password"}` | 201 created · 409 duplicate officer ID · 403 non-admin. Provisioned accounts are never admins |

### API tokens (bearer auth for external pipelines)

Officers mint their own bearer tokens; the raw value is returned **exactly once**, at
creation — only its sha256 is stored, so it can never be listed again.

| Method & path | Body / query | Effect |
|---|---|---|
| GET `/api/v1/tokens` | — | `{"tokens":[{"id","name","created_at"}]}` — metadata only, raw values never returned |
| POST `/api/v1/tokens` | `{"name":"nightly-pipeline"}` (required) | 201 → `{"id","name","token":"<64-hex>"}` · 400 missing name. Use it as `Authorization: Bearer <raw>` on any authenticated endpoint — bearer requests skip the session cookie and CSRF entirely, and carry the officer's full role (including admin endpoints) |
| DELETE `/api/v1/tokens/:id` | — | revoke; **owner-scoped** — unknown ids and other users' ids are indistinguishable. 200 → `{"ok":true}` · 404 not found / not yours |

Treat raw tokens as passwords: valid until revoked, and a leaked token grants that officer's
role to anyone holding it. Python pipelines authenticate with plain `requests` + the header —
no cookie jar or CSRF handling needed (see the Docs screen in the UI for a copy-paste client).

## Internal API — Python on :8001 (per-case)

Every endpoint is scoped by a required `case` parameter; vectors live in one shared
Postgres table (pgvector) partitioned by case_id, so cases never mix in storage or search
results. The service creates the extension and table idempotently on startup.

### GET /healthz
200 → `{"status":"ok","model_loaded":true,"db":true}` (`db` = Postgres answers SELECT 1)

### POST /v1/index?case=<id>&id=<optional uuid>&caption=<urlencoded optional>
Body: raw image bytes, `Content-Type: application/octet-stream`.
- 200 → `{"id":"..."}` — echoes the client-supplied id when given (Go is the system of record), else generates one
- 400 → undecodable/empty image · 422 missing `case`

### POST /v1/search/text?case=<id>&q=<text>&k=5
- 200 → `{"results":[{"id","score","caption"}]}` (sorted score-desc)
- 422 if `case`/`q` missing or k out of range · 503 + `Retry-After` inference budget exhausted

### POST /v1/search/image?case=<id>&k=5
Body: raw image bytes. Same response shape and errors as text search.

### POST /v1/delete-case?case=<id>
Removes all of the case's vectors from Postgres. 200 → `{"deleted":true}` · 404 unknown case (no vectors).
