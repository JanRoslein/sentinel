# Sentinel — multimodal image search (OpenCLIP ViT-B/32 + pgvector)

Internal tool for trusted police networks: officers register freely, create cases, index
images with captions, and search by text or example image. Results never cross case
boundaries; per-case ACLs (owner > editor > viewer) plus group sharing control access.
Bulk indexing reports aggregate progress only — how many images loaded, how many failed,
and a live bar of server-side embedding progress — never a per-file list.

Stack: Go/Gin API (:8080) serving the embedded single-page frontend (all assets local, no
CDN), a Python FastAPI embedding service (:8001) wrapping OpenCLIP ViT-B/32 (LAION-2B) with
per-case search on pgvector, and PostgreSQL — with the vector extension — as system of record
for users/sessions/cases/ACLs **and** the vector store. Full contract in `docs/API.md`, design
and measured performance in `docs/ARCHITECTURE.md`.

## Quickstart (Docker — recommended)

```bash
docker compose up -d --build
# → http://localhost:8080  (health: /healthz reports api + embedder + db)
```

No configuration needed: the database credentials default to sentinel/sentinel in all three
services, so a fresh start works out of the box on trusted internal networks. To use different
credentials, copy `.env.example` to `.env`, set `POSTGRES_PASSWORD` there and do it **before**
the first start — Postgres only applies it when initializing an empty data directory (changing
it later requires wiping the `pg-data` volume).

Open the UI and create an account — registration is open on this trusted network; the very
first account becomes the administrator, later accounts are plain officers. An account alone
grants no case access: cases are private until shared via ACLs or groups.

## GPU deployment (optional)

The default stack runs the embedder on CPU. For GPU inference pick the variant that matches
your card's compute capability (`nvidia-smi`):

| Card era | Compute capability | Compose file | Torch wheels |
|---|---|---|---|
| Maxwell / Pascal / Volta (GTX 9xx–10xx, P40, V100) | sm_50 – sm_70 | `docker-compose.gpu-old.yml` | CUDA 12.6 |
| Turing → Blackwell (RTX 20xx … RTX 50xx) | sm_75 – sm_120 | `docker-compose.gpu-new.yml` | CUDA 13.0 |

This is a hard split, not a preference: CUDA 13 dropped pre-Turing architectures, so the
gpu-new image can never run on Maxwell/Pascal/Volta cards (and PyTorch 2.14.x is the last
release that still ships kernels for them in its CUDA 12.6 wheels). Host requirements: an
NVIDIA driver — R580-branch covers both eras, R560+ suffices for gpu-old — plus the
[NVIDIA Container Toolkit](https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/latest/install-guide.html).

```bash
# example: Turing-and-newer card (the gpu-*.yml files are self-contained — one file is enough)
docker compose -f docker-compose.gpu-new.yml up -d --build
curl -s localhost:8001/healthz    # expect "device":"cuda"
```

## Native Windows deployment (no Docker / WSL2)

For machines that cannot run Docker Desktop or WSL2 (e.g. locked-down forensic workstations), the
app runs natively from a single folder — no containers, no virtualization, and no administrator
rights at runtime. Three double-clickable launchers cover all hardware:

| Launcher | Target hardware |
|---|---|
| `start-sentinel-cpu.bat` | No NVIDIA GPU (CPU inference) |
| `start-sentinel-gpu-old.bat` | Maxwell / Pascal / Volta — sm_50–sm_74, CUDA 12.6 wheels |
| `start-sentinel-gpu-new.bat` | Turing and newer — sm_75+, CUDA 13.0 wheels |

One-time setup on a connected machine: run `setup-windows-env.bat <variant>` to build the embedded
Python environment, then place a portable PostgreSQL 16 **with pgvector** into `pg\`. Full
instructions — including how to obtain the Postgres+vector bundle and what each launcher does step
by step — are in [docs/RUNNING.md §8](docs/RUNNING.md#8-native-windows-deployment-no-docker--wsl2)
(Czech: [RUNNING-cs.md §8](docs/RUNNING-cs.md)).

> **Status:** new path, not yet verified on a real Windows machine — see the status note in
> RUNNING.md §8.

## Offline deployment (no internet on the target machine)

The image archives live in this directory as `*.tar.gz` — one per image, produced by
`scripts/build-offline-images.sh` / `.bat` on a connected machine. Each variant needs three of them:

| Variant | Archives to load | Compose file | Target hardware |
|---|---|---|---|
| CPU | `pgvector16.tar.gz`, `sentinel-api-cpu.tar.gz`, `sentinel-embedder-cpu.tar.gz` | `docker-compose.yml` | any host, no GPU needed |
| gpu-old (CUDA 12.6) | `pgvector16.tar.gz`, `sentinel-api-cpu.tar.gz`, `sentinel-embedder-gpu-old.tar.gz` | `docker-compose.gpu-old.yml` | Maxwell…Hopper (sm_50–sm_90) |
| gpu-new (CUDA 13.0) | `pgvector16.tar.gz`, `sentinel-api-cpu.tar.gz`, `sentinel-embedder-gpu-new.tar.gz` | `docker-compose.gpu-new.yml` | Turing…Blackwell (sm_75–sm_120) |

### One-command start (recommended)

Copy this directory to the offline machine — compose files, `run.sh` / `run.bat`, and the three
archives for your variant (`images.sha256` too, if you want to verify transfer integrity with
`sha256sum -c images.sha256`) — then run:

```bash
./run.sh              # Linux/WSL — auto-detects CPU vs GPU variant
./run.sh gpu-old      # or force a specific variant explicitly
```

```bat
run.bat               :: Windows (Docker Desktop) — same behaviour
run.bat cpu           :: explicit variant
```

The script loads the archives (`docker load`), normalizes image tags (`docker tag`), starts the
stack (`docker compose up -d`) and waits for `http://localhost:8080/healthz`. Re-running it is
safe — already-loaded images are skipped and an already-running stack is left as-is.

### Manual start (same steps without the script)

```bash
docker load -i pgvector16.tar.gz
docker load -i sentinel-api-cpu.tar.gz
docker load -i sentinel-embedder-cpu.tar.gz     # or the gpu-old / gpu-new archive
docker compose up -d                            # CPU; for GPUs use -f docker-compose.gpu-{old,new}.yml
curl -s localhost:8080/healthz                  # expect {"db":"up","embedder":"up","status":"ok"}
```

GPU hosts still need the NVIDIA driver (R580 branch covers both eras) and the
[NVIDIA Container Toolkit](https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/latest/install-guide.html)
installed locally — that is host software and cannot be bundled. Verify GPU inference with
`curl -s localhost:8001/healthz` → `"device":"cuda"`.

### Troubleshooting

- **`password authentication failed for user "sentinel"`** — the `pg-data` volume was initialized
  under different credentials than the current configuration (e.g. an older `.env`). Postgres only
  applies `POSTGRES_PASSWORD` when initializing an *empty* data directory, so a mismatch cannot be
  fixed in place: either align `.env` with how the volume was originally created, or wipe and
  re-initialize — `docker compose down -v` (wipes all data) and start again.
- **Port already in use** — stop the previous stack first: `docker compose down`.

## External pipelines (bearer tokens)

Python/CI clients don't need cookies or CSRF handling: create a token in the UI (top-right →
**API tokens**), then send `Authorization: Bearer <token>` on any endpoint — it carries your
full role until you revoke it. A copy-paste `requests` client is in the Docs screen of the UI
and in `docs/API.md`.

## Development run (no Docker)

Prerequisites: Miniconda at `$HOME/miniconda3` with env `clip_api` (Python 3.11, CPU torch +
`python_service/requirements.txt`) and Go >= 1.24 on PATH. Model weights are local in
`weights/` — point `MODEL_NAME` there; nothing is downloaded from HuggingFace.

```bash
# terminal 0 — PostgreSQL with pgvector (both services create the vector extension
# idempotently at startup, so start order doesn't matter). PGPW is any password you like;
# it must match the DATABASE_URLs in terminals 1+2 below.
PGPW=postgres
docker run -d --name sentinel-dev-pg -e POSTGRES_PASSWORD="$PGPW" \
  -p 5432:5432 pgvector/pgvector:pg16

# terminal 1 — embedding service
MODEL_NAME=$PWD/weights \
DATABASE_URL="postgres://postgres:$PGPW@127.0.0.1:5432/postgres?sslmode=disable" \
  $HOME/miniconda3/envs/clip_api/bin/python -m uvicorn app:app --app-dir python_service --port 8001

# terminal 2 — API + frontend
PORT=8080 EMBEDDER_URL=http://127.0.0.1:8001 DATA_DIR=$PWD/data \
  DATABASE_URL="postgres://postgres:$PGPW@127.0.0.1:5432/postgres?sslmode=disable" \
  go run .
```

`COOKIE_SECURE=1` marks the session cookie `Secure` — set it only behind TLS; on plain-HTTP
internal deployments leave it unset (the default).

## Tests

```bash
node --test scripts/test_frontend.mjs                                        # SPA concurrency / progress / error checks
$HOME/miniconda3/envs/clip_api/bin/python -m pytest python_service/tests -q   # app + embedder (no PG needed)
scripts/test_db.sh go test ./... -race                                        # Go suites vs throwaway PG
# the pgvector store tests need SENTINEL_TEST_DSN — run the full Python suite through the same helper:
scripts/test_db.sh "$HOME/miniconda3/envs/clip_api/bin/python" -m pytest python_service/tests -q
scripts/e2e.sh                                                                # host E2E (throwaway PG + uvicorn)
docker compose up -d --build && scripts/e2e_docker.sh                         # full-stack E2E
python3 scripts/loadtest.py                                                   # concurrency harness (P=8: ~6.3 req/s)
```

`scripts/test_db.sh` starts a throwaway PostgreSQL (pgvector image) on :5433, exports
`SENTINEL_TEST_DSN`, runs the given command and tears it down — used by both the Go suites
and the pgvector store tests. Image files live under `data/cases/<case>/images/`; vectors
live in Postgres's `embeddings` table.
