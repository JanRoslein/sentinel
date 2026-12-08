"""FastAPI service: OpenCLIP ViT-B/32 (LAION-2B) embeddings + per-case search on Postgres/pgvector (contract: docs/API.md).

Run:  python -m uvicorn app:app --app-dir python_service --port 8001
Env:  MODEL_NAME (checkpoint dir or file, default ./weights), DATABASE_URL (Postgres DSN)

Every endpoint is scoped to a `case` id. Vectors live in one shared `embeddings` table
partitioned by case_id, so cases never mix — in storage or in search results. The store
is transactional with the rest of the system: case deletion cascades in one statement and
the service itself is stateless (no volume to mount; restarts are free).
"""
from __future__ import annotations

import asyncio
import io
import os
import uuid
from contextlib import asynccontextmanager

from fastapi import FastAPI, HTTPException, Query, Request
from fastapi.concurrency import run_in_threadpool
import torch
from PIL import Image

from embedder import OpenClipEmbedder
from pgstore import PgVectorStore

DEFAULT_MODEL = "weights"
DEFAULT_DSN = "postgres://sentinel:sentinel@127.0.0.1:5432/sentinel?sslmode=disable"

# Decompression-bomb guard, applied at import time so every Image.open() in this process
# inherits it: a tiny header can claim absurd dimensions (e.g. 20k×20k) and .convert("RGB")
# would then allocate gigabytes until the OOM-killer takes uvicorn down. The cap is the same
# value _decode_image reports in its error message; env MAX_IMAGE_PIXELS_MP overrides it.
MAX_IMAGE_PIXELS_MP = int(os.environ.get("MAX_IMAGE_PIXELS_MP", "200"))  # ~600 MB worst-case RGB decode RAM
Image.MAX_IMAGE_PIXELS = MAX_IMAGE_PIXELS_MP * 1_000_000


def _is_cuda_oom(exc: BaseException) -> bool:
    """True when an encode died on GPU memory exhaustion (works across torch versions)."""
    oom = getattr(getattr(torch, "cuda", None), "OutOfMemoryError", None)
    if oom is not None and isinstance(exc, oom):
        return True
    return "CUDA out of memory" in str(exc)  # older torch raises plain RuntimeError with this text


def _default_embedder() -> OpenClipEmbedder:
    return OpenClipEmbedder(os.environ.get("MODEL_NAME", DEFAULT_MODEL),
                             device=os.environ.get("SENTINEL_DEVICE") or None)


def create_app(embedder_factory=None, dsn: str | None = None, store_factory=None,
               infer_concurrency: int | None = None, queue_timeout: float | None = None) -> FastAPI:
    """Build the app. `embedder_factory` and `store_factory` are injectable so tests never
    need model weights or a live Postgres.

    Inference budget: at most `infer_concurrency` forward passes run concurrently (default:
    CPU core count; env INFER_CONCURRENCY). A request that cannot get a slot within
    `queue_timeout` seconds (env INFER_QUEUE_TIMEOUT, default 10) gets 503 + Retry-After —
    backpressure instead of unbounded queueing.
    """
    embedder_factory = embedder_factory or _default_embedder
    dsn = dsn or os.environ.get("DATABASE_URL", DEFAULT_DSN)

    state: dict = {}

    @asynccontextmanager
    async def lifespan(_app):
        embedder = embedder_factory()
        warmup = getattr(embedder, "warmup", None)  # test fakes don't have one
        if warmup is not None:
            await run_in_threadpool(warmup)
        sem_size = int(infer_concurrency or os.environ.get("INFER_CONCURRENCY") or (os.cpu_count() or 4))
        qto = float(queue_timeout if queue_timeout is not None else os.environ.get("INFER_QUEUE_TIMEOUT", "10"))

        store = (store_factory or (lambda: PgVectorStore(dsn, pool_max=sem_size + 4)))()
        # Wait for the DB to accept connections (compose starts services in parallel; a dev
        # run may start Postgres after the embedder). Fail loudly once it's clearly down.
        last_err: Exception | None = None
        for attempt in range(30):
            try:
                await run_in_threadpool(store.ensure_schema)
                break
            except Exception as exc:  # noqa: BLE001 - retried below, re-raised after the budget
                last_err = exc
                if attempt == 29:
                    raise RuntimeError(f"vector store unavailable after 30s: {exc}") from exc
                await asyncio.sleep(1)

        state.update(embedder=embedder, store=store, sem=asyncio.Semaphore(sem_size), qto=qto)
        yield
        await run_in_threadpool(store.close)

    app_ = FastAPI(title="sentinel-embedder", lifespan=lifespan)

    def _decode_image(data: bytes) -> Image.Image:
        if not data:
            raise HTTPException(status_code=400, detail="empty image body")
        try:
            im = Image.open(io.BytesIO(data))
        except Image.DecompressionBombError as exc:
            # Absurd declared dimensions — reject before .convert("RGB") allocates gigabytes.
            raise HTTPException(status_code=400, detail=f"image too large to index (limit {MAX_IMAGE_PIXELS_MP} MP)") from exc
        except Exception as exc:
            raise HTTPException(status_code=400, detail=f"undecodable image: {exc}") from exc
        if im.width * im.height > MAX_IMAGE_PIXELS_MP * 1_000_000:
            # Belt & braces for formats whose header PIL does not bomb-check at open().
            raise HTTPException(status_code=400, detail=f"image too large to index ({im.width}x{im.height}; limit {MAX_IMAGE_PIXELS_MP} MP)")
        try:
            return im.convert("RGB")
        except Exception as exc:
            raise HTTPException(status_code=400, detail=f"undecodable image: {exc}") from exc

    def _results(pairs) -> list[dict]:
        # pairs: [(id, score, caption), ...] already sorted by descending score
        return [{"id": i, "score": round(float(score), 6), "caption": cap} for i, score, cap in pairs]

    async def _encode(fn, *args):
        """Run an encode under the bounded inference budget; 503 if the queue is saturated."""
        try:
            await asyncio.wait_for(state["sem"].acquire(), timeout=state["qto"])
        except asyncio.TimeoutError:
            raise HTTPException(status_code=503, detail="embedder busy", headers={"Retry-After": "2"})
        try:
            return await run_in_threadpool(fn, *args)
        except Exception as exc:  # noqa: BLE001 - only CUDA OOM is remapped; everything else re-raises
            if _is_cuda_oom(exc):
                # GPU ran out of memory mid-encode — shed load like a saturated queue instead
                # of returning 500; the client's Retry-After logic rides it out.
                raise HTTPException(status_code=503, detail="embedder busy", headers={"Retry-After": "2"}) from exc
            raise
        finally:
            state["sem"].release()

    @app_.get("/healthz")
    def healthz():
        out = {"status": "ok", "model_loaded": "embedder" in state}
        if "embedder" in state:
            out["device"] = str(state["embedder"].device)
        if "store" in state:  # sync endpoint -> runs in the threadpool, DB probe is safe here
            out["db"] = state["store"].ping()
        return out

    @app_.post("/v1/index")
    async def index(request: Request, case: str = Query(...), id: str = "", caption: str = ""):
        if not case.strip():
            raise HTTPException(status_code=422, detail="case must be non-empty")
        data = await request.body()
        img = _decode_image(data)
        vector = await _encode(state["embedder"].encode_image, img)
        vector_id = id or uuid.uuid4().hex  # Go supplies the UUID; fallback keeps curl usable
        try:
            await run_in_threadpool(state["store"].add, case, vector_id, vector, {"caption": caption})
        except ValueError as exc:
            raise HTTPException(status_code=409, detail=str(exc))  # duplicate id
        return {"id": vector_id}

    @app_.post("/v1/search/text")
    async def search_text(case: str = Query(...), q: str = Query(...), k: int = Query(5, ge=1, le=100000)):
        if not case.strip():
            raise HTTPException(status_code=422, detail="case must be non-empty")
        if not q.strip():
            raise HTTPException(status_code=422, detail="q must be non-empty")
        vector = (await _encode(state["embedder"].encode_text, [q]))[0]
        pairs = await run_in_threadpool(state["store"].search, case, vector, k)  # don't block the loop on a scan
        return {"results": _results(pairs)}

    @app_.post("/v1/search/image")
    async def search_image(request: Request, case: str = Query(...), k: int = Query(5, ge=1, le=100000)):
        if not case.strip():
            raise HTTPException(status_code=422, detail="case must be non-empty")
        data = await request.body()
        img = _decode_image(data)
        vector = await _encode(state["embedder"].encode_image, img)
        pairs = await run_in_threadpool(state["store"].search, case, vector, k)  # don't block the loop on a scan
        return {"results": _results(pairs)}

    @app_.post("/v1/delete-case")
    async def delete_case(case: str = Query(...)):
        """Drop all of a case's vectors. Called by Go when a case is deleted."""
        if not case.strip():
            raise HTTPException(status_code=422, detail="case must be non-empty")
        removed = await run_in_threadpool(state["store"].delete_case, case)
        if removed == 0:
            raise HTTPException(status_code=404, detail="unknown case")
        return {"deleted": True}

    return app_


app = create_app()  # for `uvicorn app:app`
