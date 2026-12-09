# Architecture & Development State — clip_API

Multimodal image search API: index images once, retrieve them by **text** or by a
**query image**. A Go/Gin HTTP façade on `:8080` delegates all vector work to a Python
FastAPI service on `:8001` that wraps the SigLIP model (`google/siglip-base-patch16-256`)
and keeps embeddings in Postgres via the pgvector extension.

The wire contract between the two services — and with external clients — is defined in
[`docs/API.md`](API.md). This document explains how each component works, how they are
connected, and where development currently stands.

---

## 1. Current state of development (2026-10-24)

**Status: complete, including a performance hardening pass and the Sentinel product phase.** All 13 tasks of the
implementation plan were executed in order; the repository has one commit per task
(12 commits — Task 8, live integration, required no code change and therefore no commit).
A follow-up concurrency/performance pass (4 commits) then fixed a thread-safety race,
eliminated CPU oversubscription, and added bounded queueing with backpressure on both
services (§5 documents the design and measured results).

The **Sentinel phase** (2026-10-24) transformed the public API into an authenticated
multi-user product: per-case storage and search (vectors partitioned by case in Postgres), officer
login with 6-digit personal IDs, argon2id password hashing, CSRF-protected sessions,
per-case ACLs with group sharing, admin user provisioning, case deletion that cascades to
files + vectors, a ZIP download endpoint, and a Bootstrap 5 single-page frontend (all
assets vendored locally — no CDN) served from the Go binary via `go:embed`.

The **pgvector phase** (2026-10-24, same day) replaced the FAISS sidecar indexes with the
Postgres vector extension. Trigger: a production 500 traced to a save race — two concurrent
`/v1/index` calls for one case consumed each other's fixed-name temp file during
`os.replace()`, corrupting or losing vectors (and, after a restart, surfacing as near-zero
similarity scores). Postgres removes the entire class: every add is a committed transaction,
case deletion cascades in one statement, and the embedder becomes stateless (no volume to
mount, no load-on-startup, free restarts). At this project's scale (thousands of vectors per
case) pgvector's flat scan costs single-digit milliseconds — noise next to the 200–900 ms
inference pass that dominates every request. Gates after the migration: Python suite green
(14 app/embedder tests without PG + 8 pgstore tests against a live pgvector container), Go
suite green under `-race`, host e2e PASS with self-match score > 0.95 asserted end to end.

| Gate | Result |
|------|--------|
| `python_service` pytest suite (`tests/`) | **21 passed** (incl. per-case index/search/delete contract tests) |
| Go test suite (`go test ./...`, also clean under `-race`) | **ok** — 32 tests: 12 handler + 4 auth + 7 client + 9 store |
| Model smoke test (`scripts/smoke_model.py`) | **SMOKE OK** — feature shapes `(1, 768)`, cross-modal sanity PASS |
| Live integration (Task 8) | index → self-match score **1.0**; persistence across restart verified (`count` reloaded from disk) |
| Full-stack e2e (`scripts/e2e.sh`) | **E2E PASS** — register→login→CSRF→case→index→search→ACL grant→ZIP export→delete cascade (DB rows + files + embeddings all gone); self-match rank 1, score > 0.95 asserted |
| Load test (`scripts/loadtest.py`, 48 req @ P=8) | **6.3 req/s** host / **~7.0 req/s** containerized Postgres stack (warm), zero errors — 2.2× the pre-optimization baseline (2.9 req/s); overload at P=48 sheds exactly the excess with fast 503s (§5) |

Runtime environment on this host:

- Python service: conda env `clip_api` at `$HOME/miniconda3/envs/clip_api`,
  **Python 3.11.15**, pinned deps in `python_service/requirements.txt`:
  `torch==2.14.1+cpu` (CPU-only wheel), `transformers==5.20.2`, `psycopg[binary]==3.3.6`,
  `psycopg-pool==3.3.3`, `fastapi==0.161.1`, `uvicorn==0.54.0`, `pillow==13.0.0`,
  `numpy==2.4.6`, `pytest==9.1.1`.
- Go API: **Go 1.27.3** (`/usr/local/go/bin`), module `clip_api`, two third-party deps:
  `github.com/gin-gonic/gin v1.12.0` and `github.com/jackc/pgx/v5` (stdlib driver for
  PostgreSQL; everything else is stdlib).
- Model weights: local checkpoint in `weights/` (~0.8 GB, gitignored). No GPU on this
  host; inference runs on CPU (~200–900 ms per image/text forward pass observed live).

Both services are **not running** at the moment of writing — they were stopped after the
final e2e run to free ports `:8080`/`:8001`. Start them with the commands in §8.

---

## 2. Repository layout

```
clip_API/
├── .gitignore                     # data/, weights/, __pycache__/, *.pyc, .pytest_cache/
├── README.md                      # quick start: prerequisites, run, examples, tests
├── docs/
│   ├── API.md                     # THE shared HTTP contract (public + internal) — single source of truth
│   └── ARCHITECTURE.md            # this file
├── go.mod / go.sum                # module clip_api; gin v1.12.0, jackc/pgx/v5 (stdlib driver), google/uuid, x/crypto
├── main.go                        # Go entrypoint: store init, wiring, healthz, embedded frontend, graceful shutdown
├── internal/
│   ├── api/
│   │   ├── handlers.go            # authenticated case-scoped endpoints + auth/CSRF middleware + fan-out semaphore
│   │   └── handlers_test.go       # 12 tests against a fake embedder + real Postgres (scripts/test_db.sh)
│   ├── auth/
│   │   ├── auth.go                # argon2id PHC hashing, session minting (token+CSRF), sha256 token hashes
│   │   └── auth_test.go           # 4 tests: roundtrip, format/uniqueness, garbage rejection, session secrets
│   ├── embed/
│   │   ├── client.go              # HTTP client: case-scoped calls, deadlines, keep-alive tuning, circuit breaker
│   │   └── client_test.go         # 7 tests against httptest servers (incl. DeleteCase)
│   └── store/
│       ├── db.go                  # PostgreSQL system of record: users/sessions/groups/cases/images/jobs + ACLs
│       └── db_test.go             # 9 tests covering every entity incl. role resolution and delete cascade
├── web/                           # local frontend (embedded into the binary via go:embed — no CDN)
│   ├── index.html                 # single page: auth view, case list, workspace tabs, share/admin modals, lightbox
│   ├── app.js                     # vanilla JS SPA logic (fetch + XHR uploads with progress)
│   ├── css/sentinel.css           # Sentinel design tokens + Bootstrap overrides + @font-face
│   ├── vendor/bootstrap/          # Bootstrap 5.3.3 CSS + bundled JS, vendored locally
│   └── fonts/                     # Public Sans (400/600/700) + Inter (400/500/600), latin woff2 subsets
├── python_service/
│   ├── requirements.txt           # pinned after install (9 lines)
│   ├── conftest.py                # puts this dir on sys.path for pytest
│   ├── app.py                     # FastAPI app factory + per-case endpoints + inference budget
│   ├── embedder.py                # SiglipEmbedder: model loading, pooling, normalization, warmup (86 LOC)
│   ├── pgstore.py                 # pgvector store: embeddings table DDL, cosine search, transactional adds (~110 LOC)
│   ├── scripts/
│   │   └── smoke_model.py         # Task-4 gate: verifies the SigLIP API surface before building on it
│   └── tests/
│       ├── test_pgstore.py        # 8 tests vs a live pgvector container (cosine ordering, case isolation, dup rejection, delete counts, persistence, concurrent adds)
│       ├── test_embedder.py       # 4 tests (duck-typed fake model — no weights needed)
│       └── test_app.py            # per-case contract: index/search roundtrip, delete-case, client ids (+ backpressure)
├── scripts/
│   ├── e2e.sh                     # full-stack smoke: auth→case→index→search→ACL→ZIP→delete cascade + frontend checks (throwaway PG on :5433)
│   ├── e2e_docker.sh              # same contract against the Docker Compose stack (Postgres in containers)
│   ├── test_db.sh                 # throwaway pgvector/pgvector:pg16 harness for the Go + Python store suites (creates the vector extension, sets SENTINEL_TEST_DSN, trap cleanup)
│   └── loadtest.py                # mixed-workload load test (text/imgsearch/index), p50/p95 + error counts; bearer-token auth like a pipeline client
├── Dockerfile.api                 # Go API image (embeds the frontend via go:embed)
├── Dockerfile.embedder            # Python embedder image, CPU variant (slim python + pinned deps incl. torch 2.7.1+cpu; local weights mounted; stateless — no data volume)
├── Dockerfile.embedder.gpu        # GPU variant of the embedder image: same code/deps, torch 2.7.1+cu128 — the universal Maxwell→Blackwell wheel for driver R580
├── docker-compose.yml             # db (pgvector/pgvector:pg16, pg-data volume, no published ports) + embedder (CPU image) + api
├── docker-compose.gpu.yml         # compose override swapping the embedder to the GPU image + nvidia device reservation
├── .env.example                   # POSTGRES_PASSWORD placeholder for compose
├── weights/                       # LOCAL SigLIP checkpoint (gitignored; ~0.8 GB)
└── data/                          # runtime state (gitignored): cases/<uuid>/images/ only — vectors and relational state live in Postgres's pg-data volume
```

Total application code: **~3,400 LOC** across the core files listed above (Go backend +
frontend), plus tests. The Go binary is self-contained: API and the entire web frontend
ship in one executable (~39 MB); the database lives in PostgreSQL (`db` compose service).

---

## 3. How the components connect

```
Client (curl / any HTTP client)
   │  multipart upload in · JSON out
   ▼
Go API (Gin) :8080                        Python service (FastAPI + uvicorn) :8001
┌───────────────────────────────┐         ┌─────────────────────────────────────┐
│ main.go                       │  raw    │ app.py                              │
│  ├ /healthz  (probes embedder)│ image   │  ├ GET  /healthz                    │
│  └ api.Handler                │ bytes + │  ├ POST /v1/index?caption=…         │
│      ├ POST /api/v1/index     │ query   │  ├ POST /v1/search/text?q=&k=       │
│      ├ GET  /api/v1/search/   │ params  │  └ POST /v1/search/image?k=         │
│      │    text                │         │        │                            │
│      └ POST /api/v1/search/   │         │        ▼                            │
│           image               │         │ embedder.py  SiglipEmbedder         │
└───────────────┬───────────────┘         │  (PyTorch, CPU; L2-normalized       │
                │                         │   float32 [768])                    │
                └──────── HTTP/JSON ─────►│        │                            │
                                          │        ▼                            │
                                          │ pgstore.py  PgVectorStore           │
                                          │  psycopg pool → SQL (cosine <=>)    │
                                          └────────┬────────────────────────────┘
                                                   ▼
PostgreSQL :5432 with pgvector ◄── Go's relational store (users/sessions/cases/ACLs/tokens)
   embeddings table: id, case_id, caption, vector(768), created_at — one row per indexed image
```

**Division of labor.** Go is a thin HTTP façade: it validates multipart uploads (64 MiB
cap), parses/validates `k`, shapes JSON responses, and maps upstream failures to public
status codes. It never sees vectors — only ids, scores, and captions cross the wire.
Python owns everything vector-related: image/text decoding, SigLIP embedding, pgvector
retrieval, and persistence (each add is a committed transaction). Vectors therefore never
cross the network; images travel as **raw binary bodies** (`application/octet-stream`), not
base64. Both services share one Postgres — relational state and vectors in the same
database, so case deletion cascades through both in statements, with no sidecar files to
keep in sync.

**Transport choice.** Plain REST over gRPC (deliberate): the workload is inference-bound —
a model forward pass costs 10–100× more than any transport overhead — and REST needs no
codegen toolchain while staying verifiable with `curl`. The Go handlers depend on a small
`Embedder` interface, not on the transport, so swapping in gRPC later means replacing only
`internal/embed/client.go`.

**Process model.** Two independent processes, one per language runtime. uvicorn runs a
single process (do **not** add `--workers`: each worker would reload ~0.8 GB of weights);
blocking inference is offloaded to a threadpool via `run_in_threadpool` so the event loop
stays responsive. Go gives every incoming request its own goroutine (the idiomatic model
for I/O-bound fan-out) and bounds concurrent upstream calls with a semaphore — see §5 for
the full concurrency design and measured numbers.

---

## 4. Component details

### 4.1 `main.go` (Go entrypoint)

- Reads config from environment: `PORT` (default `8080`), `EMBEDDER_URL`
  (default `http://127.0.0.1:8001`), `DATA_DIR` (default `./data`) and `DATABASE_URL`
  (default the local Postgres DSN). No flags, no config files — YAGNI.
- Creates `<DATA_DIR>/cases/` **before** opening the store (image files still live on
  disk; only the relational state is in PostgreSQL), then opens the pgx/v5 stdlib pool.
- Builds the Gin engine in `ReleaseMode` with `Logger()` + `Recovery()` middleware, plus a
  small gzip middleware: JSON responses are compressed for clients sending
  `Accept-Encoding: gzip`, except raw image bytes (`/…/images/:id/file`) and ZIP downloads
  (`/download`), which are already binary/compressed.
- Registers `/healthz`: answers `{"status":"ok","embedder":"up"|"down","db":"up"|"down"}`
  by probing the Python service's own `/healthz` **and** pinging Postgres, each with a
  **2-second timeout**, so a dead dependency degrades to `"down"` instead of hanging.
- Wires `api.NewHandler(store, emb.NewClient(embedderURL), dataDir)` — the client is passed
  as an interface, which is what lets handler tests inject fakes.
- Serves the embedded frontend (`//go:embed web`): `/` returns `index.html` directly (the
  stdlib FileServer would 301 `/index.html` → `/`, looping) with `Cache-Control: no-cache`;
  everything else falls through to a `FileServer` over `fs.Sub(webFS, "web")` wrapped in a
  cache-header layer — `/vendor/…` and `/fonts/…` get
  `public, max-age=31536000, immutable` (they never change within a build). All assets are
  local — no CDN.
- Runs the HTTP server in a goroutine and blocks on SIGINT/SIGTERM; on signal it calls
  `srv.Shutdown` with a 5-second deadline (graceful drain of in-flight requests).

### 4.2 `internal/api/handlers.go` (authenticated case-scoped API)

Defines the `Embedder` interface — four methods (`IndexImage`, `SearchText`, `SearchImage`,
`DeleteCase`, all case-scoped) — so handlers are testable without a network and decoupled
from transport. The handler also owns a **fan-out semaphore** (`sem chan struct{}`, capacity
`embed.MaxConcurrent` = 32, injectable via `NewHandlerWithLimits` for tests): each upstream-
calling endpoint acquires a slot first and answers **503 + Retry-After** immediately when the
budget is exhausted — overload sheds load instead of piling goroutines.

**Middleware chain.** Public routes: `/api/auth/login`, `/api/auth/register` (bootstrap only),
`/api/auth/status`. Everything else sits behind two middlewares:

1. `requireAuth` — reads the `sentinel_session` cookie, sha256-hashes it, looks up the
   session row (expired sessions are rejected and deleted lazily), loads the user, and puts
   both into the gin context. Missing/invalid/expired → **401**.
2. `requireCSRF` — on POST/PUT/PATCH/DELETE the `X-CSRF-Token` header must match the
   session's CSRF secret (constant-time compare; the secret never travels in a cookie).
   Mismatch → **403**. GET/HEAD/OPTIONS are exempt.

**Case access.** Every case endpoint calls `requireCaseRole(c, min)` which resolves the
caller's effective role via `store.CaseRole` (owner > editor > viewer; direct grants and
group shares both count) and answers 403/404 before any work happens:

- **viewer** — list images, serve image bytes (lightbox), text/image search, ZIP download.
- **editor** — additionally upload/index images (`POST /api/v1/cases/:id/index`).
- **owner** — additionally manage sharing (`GET|POST|DELETE …/access`) and delete the case
  (`DELETE /api/v1/cases/:id`), which cascades: Python `DeleteCase` (best-effort — deletion
  proceeds if the embedder is down; orphaned embedding rows are inert), `os.RemoveAll` of the
  case's files, then the DB row (images/jobs/ACLs cascade via FK).

**Indexing flow.** `readUpload` caps at 64 MiB (`io.LimitReader(file, maxUploadBytes+1)`); the file
extension is allowlisted (jpg/jpeg/png/webp/bmp/tiff) and the original name stripped to a
basename. Go generates the vector id (UUID), writes `<uuid><ext>` under
`<DATA_DIR>/cases/<case>/images/`, calls `IndexImage(case, id, …)` upstream, then records the
row — on any failure after the write, the file is removed so no orphan bytes survive.

**Search.** `kFrom` validates output N k ∈ 1..500 (default 5); both search endpoints support
multi-case fan-out. `scope=all` retrieves up to `exportCap` scores per case instead of a server
top-k prefilter; score cutoff + global Top/Bottom N are selected from the full retrieved pool,
while rendering is bounded (SPA max 500). Legacy calls without `scope=all` retain server top-k.

Error mapping (`embedError`) is the key contract between layers:

| Upstream failure | Public response |
|---|---|
| `*embed.ServiceError` with status 4xx (e.g. undecodable image) | **400**, body prefixed `"bad request to embedder: "` + upstream detail |
| `*embed.ServiceError` with status 503 (upstream busy, or circuit breaker open) | **503** `{"error":"embedder busy"}` + `Retry-After: 2` |
| Anything else — connection refused, timeout, other 5xx | **502** `{"error":"embedder unavailable"}` (details logged server-side only) |

Internal errors go through `logErr`: the real error is logged, clients get a generic 500.

### 4.3 `internal/embed/client.go` (Python-service client)

Plain `net/http`, no dependencies beyond stdlib. One shared `http.Client`:

- **Per-operation deadlines** — searches get a 10 s context deadline, indexing 60 s; the
  client-level 120 s timeout remains as an absolute backstop. A sick upstream can therefore
  hold at most one goroutine per in-flight request for its op's deadline, never longer.
- **Keep-alive tuning** — `Transport.MaxIdleConnsPerHost = MaxConcurrent` (32). The Go
  default of 2 idle connections per host would re-dial constantly under concurrency against
  a single upstream.
- **Circuit breaker** — after 3 consecutive failures (transport error, non-2xx, or bad
  JSON) the client fails fast with `ServiceError{503}` for 2 s without touching the network;
  success resets it. Without this, a dead embedder holds one goroutine per request for the
  full deadline — an OOM path under load.

- `IndexImage(caseID, id, data, caption)` → POST `/v1/index?case=…&id=…&caption=…` with the
  raw bytes as body and `Content-Type: application/octet-stream`. Query values are
  percent-encoded (`+` rewritten to `%20` so the query string matches the contract's style);
  empty id/caption omit their params.
- `SearchText(caseID, q, k)` → POST `/v1/search/text?case=…&q=…&k=…`, no body.
- `SearchImage(caseID, data, k)` → POST `/v1/search/image?case=…&k=…` with raw bytes.
- `DeleteCase(caseID)` → POST `/v1/delete-case?case=…`; removes all of the case's vectors
  from Postgres on the Python side.
- `Healthz()` → GET `/healthz`; returns nil on any 2xx (caller's context bounds it —
  main.go uses a 2 s probe timeout).

All calls funnel through one private `do(method, url, contentType, body, out)`: checks the
breaker, builds the request, reads at most 1 MiB of response, converts non-2xx into a typed
`ServiceError{Status, Body}` (which is what lets handlers distinguish 4xx from 503 from
other failures), and feeds the result back to the breaker. JSON decoding failures surface as
`bad embedder response: …`.

### 4.4 `python_service/app.py` (FastAPI service)

Structured around an **app factory** for testability:

```python
def create_app(embedder_factory=None, dsn=None, store_factory=None,
               infer_concurrency=None, queue_timeout=None) -> FastAPI
```

- The module-level `app = create_app()` exists only so `uvicorn app:app` works. Tests call
  `create_app(embedder_factory=lambda: FakeEmbedder(), store_factory=FakeStore)` and never touch
  real weights or a live Postgres (and can shrink the inference budget to force backpressure).
- **Inference budget** — at most `infer_concurrency` forward passes run concurrently
  (default: CPU core count; env `INFER_CONCURRENCY`). Every encode goes through `_encode`,
  which acquires an `asyncio.Semaphore` slot with a bounded wait (`queue_timeout`, default
  10 s, env `INFER_QUEUE_TIMEOUT`) and answers **503 + Retry-After** on timeout — the
  Python-side half of the backpressure design (§5).
- **Lifespan** (runs once at startup): instantiates the embedder, runs its `warmup()` in a
  threadpool (guarded by `getattr` so test fakes without one still work), creates the
  semaphore, then builds the `PgVectorStore` (lazy psycopg pool) and runs `ensure_schema()` —
  idempotent DDL that creates the vector extension and the `embeddings` table when missing.
  The schema step retries for up to 30 s so a Postgres that is still starting does not kill
  the service; after that it fails loudly. State lives in a closure dict.
- **POST /v1/index?caption=** — reads the raw body, decodes with PIL (`_decode_image`:
  empty → 400 `"empty image body"`; undecodable → 400 `"undecodable image: …"`), encodes
  via `_encode(embedder.encode_image)` (threadpool under the budget), assigns
  `uuid.uuid4().hex` (32-hex id) when the client didn't supply one, and INSERTs into
  `embeddings`. The insert **is** the persistence — a committed transaction — so there is no
  separate save step and concurrent adds serialize through MVCC instead of temp-file swaps.
  Returns `{"id"}`.
- **POST /v1/search/text?q=&k=** — FastAPI validates `q` presence and `k ∈ [1,50]`
  (422 on violation); blank-but-present `q` is rejected with an explicit 422; encodes the
  single query text under the budget and searches **in a threadpool** so a flat scan never
  blocks the event loop.
- **POST /v1/search/image?k=** — same decode/encode path as index, no persistence.
- Results are shaped by `_results`: the query already returns `(id, score, caption)` rows;
  scores are rounded to 6 decimals.

### 4.5 `python_service/embedder.py` (SigLIP wrapper)

`SiglipEmbedder(model_name, device=None)`:

- **CPU threading** — sets `torch.set_num_threads(1)` (env `TORCH_NUM_THREADS`) before
  loading the model. With PyTorch's default (all cores spawned per op), N concurrent
  requests oversubscribe an N-core machine Nx-fold and throughput collapses under load;
  one core per forward pass + request-level concurrency is strictly better on CPU (§5).
- Loads via `AutoModel.from_pretrained(...).to(device).eval()` +
  `AutoProcessor.from_pretrained(...)`. Device auto-detects CUDA, falls back to CPU.
- **`warmup()`** — one dummy forward pass per tower at startup (called by the app's
  lifespan), so the first real request doesn't pay allocator/kernel-init cost (~3× slower
  cold, measured).
- **`dim` property** — reads `config.projection_dim`, falling back to
  `text_config.hidden_size`. The fallback is *load-bearing* for this checkpoint: its
  minimal `config.json` (see §7) has no top-level `projection_dim`, so dim resolves via
  the text tower's hidden size = **768**.

Two encoding paths, both returning L2-normalized float32 numpy arrays:

- **`encode_text(texts)`** → `[n, 768]`. Calls the processor with the training-time text
  settings — `padding="max_length", max_length=64, truncation=True` (SigLIP was trained
  on fixed-length padded sequences) — plus explicit `return_attention_mask=True`
  (required under transformers v5; see §6). Runs `model.get_text_features(input_ids,
  attention_mask)` unimodally.
- **`encode_image(image)`** → `[768]`. Converts non-RGB to RGB, runs the image processor,
  then `model.get_image_features(pixel_values)`.

Two version-tolerance shims make this module stable across transformers releases:

- `_as_embedding(out)` — `get_text_features`/`get_image_features` return either a raw
  tensor or an output object with `.pooler_output` depending on version/class; both are
  normalized to the pooled tensor. (With the installed transformers 5.20.2 and the v1
  `SiglipModel` class, it is the **object** variant.)
- `_normalize(t)` — L2-normalizes with a `clamp_min(1e-12)` guard against zero vectors,
  then converts to float32 numpy. Normalization here (not in pgvector) is what makes the
  cosine distance operator equal true cosine similarity downstream.

Unimodal calls go through `get_*_features` deliberately: the model's full `forward()`
runs **both** towers and computes cross-modal logits, which would waste half the compute
and return a different shape.

### 4.6 `python_service/pgstore.py` (pgvector store)

Exact cosine search over L2-normalized vectors, backed by one Postgres table:

- **Schema** — `ensure_schema()` is idempotent DDL run at startup: it creates the vector
  extension (pinned to `public`) and an `embeddings` table (`id text PK`, `case_id`,
  `caption`, unbounded-dimension `vector`, `created_at`) plus a btree on `case_id`. The id is
  `text`, not `uuid`: client-supplied ids are part of the wire contract and were never
  restricted to UUID format.
- **Cosine via `<=>`** — search orders by pgvector's cosine distance; since every vector is
  L2-normalized, `1 - distance` is exactly the cosine similarity reported to clients. A flat
  scan per case costs single-digit milliseconds at demo scale (thousands of rows); if a
  single case ever grows past ~50k vectors, add an HNSW index on `(vector)` without changing
  this interface.
- **Concurrency** — psycopg's `ConnectionPool` is thread-safe and every operation runs in its
  own short transaction, so the store can be shared across uvicorn's threadpool as-is. This
  replaces the FAISS-era re-entrant lock plus temp-file save dance: concurrent adds serialize
  through MVCC (the fixed-name `os.replace` race that corrupted indexes is gone by
  construction), and a multi-threaded regression test hammers concurrent adds to prove no
  errors and no lost rows.
- `add(case_id, id, vector, meta)` — INSERT with `ON CONFLICT (id) DO NOTHING`; rowcount 0 →
  `ValueError("duplicate id …")` (the app maps it to 409).
- `search(case_id, vector, k)` → `[(id, score, caption), …]` descending; empty case or
  `k <= 0` → `[]`.
- `delete_case(case_id)` — one DELETE; returns the removed row count (the app maps 0 to 404).
- **Statelessness** — no in-memory index: a fresh process on the same DSN sees everything,
  restarts are free, and there is nothing to back up beyond Postgres itself.

### 4.7 Scripts

- **`python_service/scripts/smoke_model.py`** — the Task-4 gate that pins down the model's
  API surface *before* service code depends on it: loads the checkpoint, prints the model
  class / projection_dim / hidden sizes, runs unimodal text and image encodes (asserting
  shapes `(1, 768)`), and does a cross-modal sanity check (red square vs. red/blue
  captions). Exits with `SMOKE OK`. It is the first thing to re-run after any transformers
  upgrade — it fails loudly before anything else can break silently.
- **`scripts/e2e.sh`** — the final gate: boots the Python service (fresh temp data dir;
  model from local `weights/` when present, else HF hub name) and the Go API, generates a
  red and a blue square, indexes both through the **public** API, prints the text→image
  ranking for human inspection, then hard-asserts that image self-match ranks #1 with
  score > 0.95. Prints `E2E PASS` on success; cleans up its processes via an EXIT trap.
- **`scripts/loadtest.py`** — mixed-workload load test against the public API (50% text
  search, 25% image search, 25% index): reports wall time, throughput, per-op mean/p50/p95/
  max latency and non-2xx counts. Used for the before/after measurements in §5; run with
  the conda env python (needs PIL).

### 4.8 Tests (TDD map)

Every component was built red→green:

| Suite | Count | What it pins down | Fakes used |
|---|---|---|---|
| `tests/test_pgstore.py` | 8 | cosine ordering (incl. anti-parallel → −1), case isolation, duplicate-id rejection, empty-case search, delete counts + unknown-case 0, persistence across store instances; **concurrent adds from 8 threads** (regression guard for the FAISS-era save race) — run against a live pgvector container via `scripts/test_db.sh` | none (real Postgres) |
| `tests/test_embedder.py` | 4 | `_as_embedding` handles both return variants; normalization → unit-norm float32; text path uses training-time padding (`max_length`, 64); image path returns one normalized vector | duck-typed `FakeModel`/`FakeProcessor` (no weights) |
| `tests/test_app.py` | 10 | **per-case contract**: index+search roundtrip within a case, cases never mix, client-supplied ids echoed, delete-case removes the case's vectors (and 404s when unknown); garbage → 400 `"undecodable"`; missing `case`/`q` → 422; **saturated inference budget → 503 + Retry-After** while an in-flight request still succeeds | content-hash `FakeEmbedder` + in-memory `FakeStore` (no weights, no Postgres) |
| `internal/embed/client_test.go` | 7 | raw-body passthrough + case/id/caption query encoding; empty-id omission; URL building for text search; result decoding; **DeleteCase sends the case param**; non-2xx → typed `ServiceError` with status+body; **circuit breaker opens after 3 consecutive failures and short-circuits without a network call** | `httptest.Server`s |
| `internal/auth/auth_test.go` | 4 | argon2id roundtrip (right password verifies, wrong does not); PHC format + per-hash salt uniqueness; garbage/wrong-variant/zero-param strings rejected; session minting — 64-hex token+CSRF, hash consistency, independent secrets, TTL ≈ 12 h | none (real argon2id) |
| `internal/store/db_test.go` | 9 | users/sessions CRUD + expiry cleanup; groups with auto-member creator; **role resolution: owner > direct grant > group share, unrelated user gets nothing**; case list scoping per user; image rows; job lifecycle counters; **delete cascade** (images/jobs/ACLs vanish with the case) | real Postgres via `scripts/test_db.sh` (per-test schema) |
| `internal/api/handlers_test.go` | 12 | bootstrap register → admin, registration closes after first account; uniform 401 on bad credentials; **mutation without/wrong CSRF → 403**; `/me` + `/status`; case ACLs (stranger 403, grant→200, viewer can't upload/manage, revoke restores 403); index stores file+row and calls embedder with the client id; bad extension/missing file → 400; **search is case-scoped end to end**; **delete cascade verified on disk + DB + embeder call**; group share grants access via membership (non-owner can't manage members); admin provisioning (403 non-admin, 409 duplicate, provisioned login works, hash never serialized); ZIP download (valid zip, cross-case ids dropped); **fan-out budget exhausted → 503 + Retry-After**; upstream 4xx/5xx/503 mapping | `fakeEmbedder` + real Postgres via `scripts/test_db.sh` |

### 4.9 `internal/store` + `internal/auth` (Sentinel persistence & security)

**`store/db.go`** — the system of record, now **PostgreSQL** via `jackc/pgx/v5`'s stdlib
driver over `database/sql` (no ORM; queries are plain SQL with `$N` placeholders). The DSN
comes from `DATABASE_URL` (default `postgres://sentinel:sentinel@127.0.0.1:5432/sentinel?sslmode=disable`).
A pool of 20 connections (`MaxOpenConns(20)`) replaces the old single-connection SQLite
design — the "no nested queries on open Rows" discipline is kept anyway (list methods drain
their outer rows before per-row follow-ups), which also keeps query plans simple. Tests run
against a real Postgres: each test gets its own schema (`tst_<hex>` via `search_path` in the
DSN, created/dropped around the test) so suites stay isolated and parallel-safe;
`scripts/test_db.sh` boots a throwaway `pgvector/pgvector:pg16` on port 5433 for that.

Schema: `users` (6-digit officer ID PK, name, argon2id PHC hash, is_admin), `sessions`
(sha256 token-hash PK, user FK cascade, csrf_token, expiry), `groups` + `group_members`,
`cases` (UUID PK) + `case_members` + `case_group_shares` (roles CHECK-constrained to
editor/viewer — ownership is the `owner_id` column itself), `images` (client-supplied UUID
PKs, case FK cascade), `jobs` (bulk-index progress counters), and `api_tokens` (name +
sha256 token hash per user; the raw 64-hex bearer token is returned exactly once at
creation — only its hash is stored). Foreign keys are ON by default in Postgres, so
deleting a case cascades images/jobs/ACLs in one statement.

Key methods: `CaseRole(caseID, userID)` resolves the effective role by taking the max of
owner / direct grant / group share; `ListCasesForUser` returns exactly the cases the user
can access (the three EXISTS clauses mirror `CaseRole`); `GetSession` rejects and deletes
expired sessions lazily. Token methods: `CreateToken` (random 32 bytes → 64-hex raw, sha256
stored), `ListTokensForUser` (name + id only — never the hash or raw value),
`DeleteToken`, `GetUserByTokenHash` (the bearer-auth lookup).

**`auth/auth.go`** — everything password/session-related, isolated so no other package can
accidentally log or serialize a hash:

- **argon2id** at OWASP-recommended interactive parameters (m=64 MiB, t=3, p=4, 16-byte
  random salt) → PHC strings. `VerifyPassword` parses the stored parameters (future upgrades
  don't force re-hashing) and compares in constant time; malformed/wrong-variant strings are
  rejected before any crypto runs.
- **Sessions**: `NewSession()` mints a 256-bit bearer token + an independent 256-bit CSRF
  secret with a 12 h TTL. Only the sha256 of the token is ever persisted (`HashToken`); the
  raw value lives solely in the HttpOnly cookie.

---

## 5. Concurrency & backpressure design (performance pass)

The baseline load test (48 requests, parallelism 8, mixed workload) exposed the problem:
with PyTorch's default intra-op threading and an unbounded threadpool, **parallelism made
things worse** — wall 16.8 s / 2.9 req/s with per-request latency ballooning to 3–4× its
isolated value (text search averaged 2079 ms vs ~80 ms alone). The CPU was oversubscribed
~8-fold and requests piled up without bound.

The fix is a two-layer bounded design: each layer has an explicit capacity, and anything
beyond it is rejected fast with **503 + Retry-After** instead of queued indefinitely.

```
Client ──► Go :8080                     Python :8001                 CPU (8 cores)
          │ one goroutine per request   │ asyncio event loop         │
          │ sem(32): in-flight cap      │ Semaphore(cores=8):        │ 8 forward passes,
          │ full → immediate 503        │ concurrent-encode cap      │ one core each
          │                             │ wait >10 s → 503           │ (torch.set_num_threads(1))
          └── per-op deadlines (search 10 s / index 60 s) + circuit breaker (3 fails → open 2 s)
```

**Layer 1 — Go fan-out budget.** `Handler.sem` (capacity 32 = `embed.MaxConcurrent`) caps
concurrent upstream calls; excess requests get a fast 503 `"server busy"` without touching
Python. Per-op deadlines bound how long an in-flight request can hold a slot, and the
client's circuit breaker stops hammering a dead embedder (3 consecutive failures → fail
fast for 2 s).

**Layer 2 — Python inference budget.** `asyncio.Semaphore(cores)` caps concurrent forward
passes at one per core; each pass runs single-threaded (`torch.set_num_threads(1)`) so the
8 in-flight requests map cleanly onto the 8 cores. A request that cannot get a slot within
10 s gets 503 `"embedder busy"`. pgvector queries run as short transactions on a psycopg
pool, off the event loop; startup warmup removes cold-call latency from the first real
request.

**Measured results (same host, same workload — 48 requests: 24 text + 12 image-search +
12 index):**

| Parallelism | Wall | Throughput | Text mean | Image-op mean | Errors |
|---|---|---|---|---|---|
| P=8 baseline (pre-fix) | 16.84 s | 2.9 req/s | 2079 ms | ~3340 ms | none |
| P=8 post-fix | **7.58 s** | **6.3 req/s** | **702 ms** | **~1695 ms** | none |
| P=48 overload (post-fix) | 4.39 s | 10.9 req/s | p95 3714 ms, max 3908 ms | p95 ~4060 ms | **exactly 16 fast 503s** (= P − Go budget of 32) |

At P=48 the system sheds exactly the excess (48 concurrent − 32 slots = 16 rejections),
completes the rest at full capacity, and keeps max latency bounded (~4.4 s queue wait) —
whereas pre-fix behavior would have piled all 48 into an unbounded queue with no rejection
and unbounded tail latency.

**Containerized stack (Postgres).** The same workload re-measured on the Docker Compose
stack (`db` + `embedder` + `api`, PostgreSQL via pgx/v5 stdlib, pool of 20 connections —
`MaxOpenConns(20)` in `store.Open`) after adding gzip for JSON responses and long-lived
cache headers for static assets:

| Run (48 req @ P=8) | Wall | Throughput | Text p95 | Image-op p95 | Errors |
|---|---|---|---|---|---|
| Before (first run on freshly rebuilt stack — cold pool/index) | 10.15 s | 4.7 req/s | 4026 ms | ~5040 ms | none |
| After (warm; stable across two runs) | **~6.9–7.0 s** | **~6.8–7.0 req/s** | **~673–744 ms** | **~1640–1790 ms** | none |

The before/after gap is dominated by cold-start state (first Postgres pool connections,
vector extension/table DDL on a fresh volume) rather than the transport changes — the harness does not
send `Accept-Encoding`, so gzip is not exercised under load. What the transport work buys:
JSON responses are gzipped for clients that accept it (`Content-Encoding: gzip` +
`Vary: Accept-Encoding`; raw image bytes `/…/images/:id/file` and ZIP `/download` are
excluded — already binary/compressed), and vendored assets/fonts serve with
`Cache-Control: public, max-age=31536000, immutable` while `index.html` serves
`no-cache` — so a redeploy only re-downloads the HTML shell.

**Tuning knobs:** `INFER_CONCURRENCY` (Python; default = core count), `INFER_QUEUE_TIMEOUT`
(Python; default 10 s), `TORCH_NUM_THREADS` (default 1). The Go budget is the constant
`embed.MaxConcurrent` (32) — raise it if you add cores or want more headroom, but keep it
≥ Python's concurrency so backpressure happens in exactly one place.

**Deliberately not done:** micro-batching of forward passes (the biggest remaining
throughput lever under sustained load: +~25 ms latency for 2–4× throughput) — the P=8
numbers show the current design already saturates cores at modest concurrency, so it is
deferred until real demand appears. `uvicorn --workers` remains off (each worker would
reload ~0.8 GB of weights).

---

## 6. Request lifecycles (end to end)

Every lifecycle starts with the same **common prefix**: `requireAuth` (cookie → sha256 →
session row → user; expired sessions rejected and deleted lazily), then — for mutations —
`requireCSRF` (`X-CSRF-Token` header, constant-time compare), then a case-role check that
403/404s before any work happens.

### Index an image — `POST :8080/api/v1/cases/:id/index` (multipart: file, caption)

1. Auth + CSRF prefix; caller must hold **editor** or better on the case. Handler reads the
   multipart `file` field (≤ 64 MiB), allowlists the extension, generates a UUID id and
   writes `<uuid><ext>` under `<DATA_DIR>/cases/<case>/images/`.
2. `embed.Client.IndexImage(case, id, …)` POSTs the **raw bytes** to
   `:8001/v1/index?case=…&id=…&caption=…` (60 s deadline).
3. FastAPI decodes the body with PIL → RGB image; undecodable/empty → 400 back through Go as a 400 passthrough.
4. `SiglipEmbedder.encode_image` (threadpool): processor → pixel values → vision tower → pooled features → L2-normalized float32 `[768]`.
5. `PgVectorStore.add(case, id, vector, {"caption": …})` — a single committed INSERT into the
   case's rows of `embeddings`; there is no separate save step (the insert **is** persistence).
6. Python returns `{"id"}`; Go records the `images` row and wraps it as **201** `{"id","caption"}` (file removed on any failure after the write).

### Text search — `POST :8080/api/v1/cases/:id/search/text?q=…&k=5`

1. Auth prefix; caller needs **viewer** or better. Handler validates `q` (400 if empty) and
   `k` (default 5, range 1..500 — the top-N/bottom-N review cap).
2. Client POSTs to `:8001/v1/search/text?case=…`; FastAPI encodes the single query with the text tower (`padding=max_length`, mask on) → normalized `[768]`.
3. pgvector cosine search (`ORDER BY vector <=> $1`) over **this case's rows only** (cosine, since both sides are unit-norm).
4. One statement returns id, score (1 − distance) and caption; Go returns **200** `{"query","results"}`.

### Image search — `POST :8080/api/v1/cases/:id/search/image` (multipart: file, k)

Identical to text search except the query vector comes from the vision tower on the
uploaded image; response is `{"results"}` without a `query` field.

**Score semantics:** cosine similarity in [-1, 1]; identical images give ~1.0 (observed
exactly 1.0 — CPU inference is deterministic for identical inputs).

---

## 7. Version-specific notes (transformers 5.x) — read before upgrading

The installed stack resolved to **transformers 5.20.2**, and three behaviors differ from
the 4.x-era assumptions in the original plan. All are handled, but they explain code that
looks defensive:

1. **Tokenizer is a `GemmaTokenizer` (fast), not Siglip's.** Its `model_input_names` is
   just `["input_ids"]`, so tokenizers default to *not* returning an attention mask.
   Without explicit `return_attention_mask=True`, padded positions would be attended as
   real tokens and text embeddings would silently degrade. Hence the flag in both
   `embedder.py` and `smoke_model.py`.
2. **`AutoModel` resolves this checkpoint to v1 `SiglipModel`** (the config declares
   `model_type: "siglip"` with a minimal sub-config). All 408 weight tensors load cleanly,
   so the architecture is compatible — but `get_text_features`/`get_image_features` return
   `BaseModelOutputWithPooling`, not raw tensors. `_as_embedding()` handles both variants
   so a future release that returns tensors (or resolves to `Siglip2Model`) keeps working.
3. **Minimal config → dim fallback.** The checkpoint's `config.json` carries no top-level
   `projection_dim`; the embedder falls back to `text_config.hidden_size` (768). If you
   ever see `RuntimeError: could not determine embedding dim`, re-run the smoke test first.

Also note the harmless startup warning about `eos_token_id … within 0..31999, got 49407`: it is a
config-validation quirk — SiglipTextConfig carries an XLM-R legacy default eos id while this
tokenizer's real vocab is 32 000 (`</s>` = id 1). We pass explicit input_ids from the
processor, so the mismatch never reaches the forward pass (verified in the smoke test).

**Upgrade procedure:** bump transformers → run `smoke_model.py` (must print SMOKE OK) →
run pytest + e2e → update `requirements.txt`. The smoke test is designed to fail loudly
first.

---

## 8. Running it

```bash
# terminal 1 — embedding service (uses local weights/; first run loads ~0.8 GB into RAM)
cd clip_API
MODEL_NAME=$PWD/weights \
DATABASE_URL='postgres://sentinel:sentinel@127.0.0.1:5432/sentinel?sslmode=disable' \
  $HOME/miniconda3/envs/clip_api/bin/python -m uvicorn app:app --app-dir python_service --port 8001

# terminal 2 — public API
export PATH="/usr/local/go/bin:$PATH"
go build -o /tmp/clip_api . && PORT=8080 EMBEDDER_URL=http://127.0.0.1:8001 /tmp/clip_api
```

Environment variables: `PORT` (Go, default 8080), `EMBEDDER_URL` (Go, default
http://127.0.0.1:8001), `MODEL_NAME` (Python, default the HF hub name — point it at a
local dir like `$PWD/weights` to skip downloads; **recreate cases when switching models**,
vectors from different models are not comparable), `DATABASE_URL` (both services, default
the local Postgres DSN — must be a pgvector-capable server; the embedder creates the
extension and table idempotently on startup), `INFER_CONCURRENCY` (Python, default = CPU core count — max concurrent forward passes),
`INFER_QUEUE_TIMEOUT` (Python, default 10 s — bounded wait before a request gets 503),
`TORCH_NUM_THREADS` (default 1 — see §5).

```bash
# authenticated: session cookie or bearer token (see docs/API.md)
curl -F "file=@photo.jpg" -F "caption=a red square" localhost:8080/api/v1/cases/<case-id>/index
curl 'localhost:8080/api/v1/cases/<case-id>/search/text?q=a%20red%20square&k=5'
curl -F "file=@query.png" -F "k=5" localhost:8080/api/v1/cases/<case-id>/search/image
```

Verification commands: `cd python_service && $HOME/miniconda3/envs/clip_api/bin/python -m
pytest tests/ -q` (app + embedder, no PG needed) · `scripts/test_db.sh go test ./... -race`
(ok; also runs the pgvector store tests when given a Python command) ·
`./scripts/e2e.sh` (E2E PASS) · `$HOME/miniconda3/envs/clip_api/bin/python scripts/loadtest.py`
(throughput + latency report, §5).

---

## 9. Deviations from the original plan (traceability)

The implementation followed the plan task-by-task; these are the deliberate departures,
each forced by this host or by a bug in the plan's untested code:

1. **No toolchain bootstrap** — conda 26.5.3 (`~/miniconda3`) and Go 1.27.3
   (`/usr/local/go/bin`) already existed; only the `clip_api` env (Python 3.11.15) was created.
2. **`weights/` added to `.gitignore`** — the plan's ignore list predates local weights and would have committed ~1.5 GB of model files.
3. **Local checkpoint instead of HF download** for smoke test, live integration, and e2e (per user instruction); `e2e.sh` falls back to the hub name when `weights/` is absent.
4. **transformers 5.20.2 vs assumed 4.x** — see §6; net code change: explicit `return_attention_mask=True`.
5. **Fixed a syntax error in the plan's `app.py`** — `index(caption="", request)` and
   `search_image(k=Query(…), request)` put a non-default parameter after a default one,
   which is invalid Python; parameters were reordered (FastAPI resolves by name).
6. **Fixed a plan self-contradiction in the Go client** — its test asserts `%20` for spaces
   but `url.QueryEscape` emits `+`; the client now rewrites `+` → `%20`.
7. **Fresh data dir before Task 12's live demo** — Task 8's persistence check had left an
   identical red vector that could have won FAISS tie-breaking at rank 1; persistence was
   already verified, so the store was reset for a deterministic demo.

Known limitations (by design): per-case flat scan is O(n·d) — fine to ~5×10⁴ vectors per
case, add an HNSW index beyond that; single uvicorn process (no `--workers`); no pagination
on search results. Solid-color test images are degenerate ViT inputs — the e2e hard-asserts
only plumbing + self-match; validate retrieval quality with real photos before trusting
text→image ranking semantics.

---

## 10. GPU inference (optional)

The default stack runs CPU inference. For NVIDIA GPUs, use one of the two embedder variants —
pick by card era (`nvidia-smi` → compute capability):

| Variant | Compose override | CUDA | Kernels in wheel | Target cards |
|---------|------------------|------|------------------|--------------|
| `sentinel-embedder-gpu-old` | `docker-compose.gpu-old.yml` | 12.6 | sm_50 → sm_90 | Maxwell (GTX 9xx), Pascal (GTX 10xx, P100), Volta (V100) — plus Turing/Ampere/Hopper |
| `sentinel-embedder-gpu-new` | `docker-compose.gpu-new.yml` | 13.0 | sm_75 → sm_120 | Turing (RTX 20xx, T4) and newer, through Blackwell (RTX 50xx) |

Why two variants (hard constraint, not preference): CUDA 13 dropped Maxwell/Pascal/Volta
(CC < 7.5), so cu130 wheels can never run on pre-Turing cards; conversely PyTorch 2.14.x is the
last release that still ships pre-Turing kernels (in its cu126 wheels) — from 2.15 onward those
GPUs require building torch from source. All three embedder images share ONE torch version
(2.14.1); only the wheel variant differs (+cpu / +cu126 / +cu130).

- **Host prerequisites:** an NVIDIA driver — branch **R580.x** covers both eras: it is the last
  branch supporting Maxwell/Pascal/Volta and is CUDA 13.0's corresponding driver branch (it runs
  all of CUDA 12.x as well). For Turing-and-newer-only fleets any current driver works. Plus the
  [NVIDIA Container Toolkit](https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/latest/install-guide.html).
  Verify with: `docker run --rm --gpus all nvidia/cuda:12.8.0-base-ubuntu22.04 nvidia-smi | head -3`
- **Run:** `docker compose -f docker-compose.yml -f docker-compose.gpu-new.yml up --build` (or the
  `-old` override) — default `docker compose up` is unchanged (CPU embedder).
- **Verify:** `curl -s localhost:8001/healthz` → `"device":"cuda"`. Force CPU on a GPU host for
  comparison with env `SENTINEL_DEVICE=cpu` on the embedder service.
- **Wheel audit without a GPU:** `docker run --rm -v $PWD/scripts/check_gpu_wheel.py:/probe.py:ro <image> python /probe.py --require=sm_50,sm_90`
  (or `--require=sm_75,sm_120`) — extracts the gencode specs compiled into libtorch_cuda.so.
- **Concurrency note:** the bounded inference budget (`INFER_CONCURRENCY`) is unchanged on
  GPU; concurrent requests share one CUDA context and serialize on the default stream, which
  is fine for ViT-B/32 (deliberately not adding streams — YAGNI).
- **Cross-device drift:** CPU vs GPU forward passes differ in last ULPs; at CLIP-scale
  similarity scores (~0.2–0.4) this is negligible and existing vectors remain usable across a
  CPU↔GPU build switch (no re-embedding required).
