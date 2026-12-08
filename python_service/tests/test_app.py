"""Tests for the FastAPI app (per-case contract). No real weights, no Postgres —
fake embedder + in-memory store stand-ins; the pgvector store itself is covered by
tests/test_pgstore.py against a live database."""
import hashlib
import io
import threading
import time

import numpy as np
from fastapi.testclient import TestClient
from PIL import Image

import app as app_module


class FakeEmbedder:
    """Deterministic content-hash embeddings — no model weights needed."""

    dim = 8

    def _vec(self, seed: bytes) -> np.ndarray:
        rng = np.random.default_rng(int.from_bytes(hashlib.sha256(seed).digest()[:4], "big"))
        v = rng.standard_normal(self.dim).astype(np.float32)
        return v / np.linalg.norm(v)

    def encode_text(self, texts):
        return np.stack([self._vec(t.encode()) for t in texts])

    def encode_image(self, img):
        buf = io.BytesIO()
        img.save(buf, format="PNG")
        return self._vec(buf.getvalue())


class FakeStore:
    """In-memory stand-in for PgVectorStore (same interface, no Postgres needed)."""

    def __init__(self):
        self.rows: dict[str, tuple[str, np.ndarray, str]] = {}  # id -> (case_id, unit vec, caption)

    def ensure_schema(self):
        pass

    def add(self, case_id: str, id: str, vector, meta=None):
        if id in self.rows:
            raise ValueError(f"duplicate id {id!r}")
        v = np.asarray(vector, dtype=np.float32).ravel()
        n = float(np.linalg.norm(v))
        self.rows[id] = (case_id, v / n if n else v, (meta or {}).get("caption", ""))

    def search(self, case_id: str, vector, k):
        if k <= 0:
            return []
        q = np.asarray(vector, dtype=np.float32).ravel()
        out = []
        for id_, (cid, v, cap) in self.rows.items():
            if cid != case_id:
                continue
            nq = float(np.linalg.norm(q))
            score = float(np.dot(q, v) / nq) if nq else 0.0  # stored vectors are unit-norm
            out.append((id_, score, cap))
        out.sort(key=lambda r: -r[1])
        return out[:k]

    def delete_case(self, case_id: str):
        ids = [i for i, (cid, _, _) in self.rows.items() if cid == case_id]
        for i in ids:
            del self.rows[i]
        return len(ids)

    def ping(self):
        return True

    def close(self):
        pass


def _png(color: tuple) -> bytes:
    buf = io.BytesIO()
    Image.new("RGB", (32, 32), color).save(buf, format="PNG")
    return buf.getvalue()


RAW = {"Content-Type": "application/octet-stream"}


def test_index_and_search_roundtrip():
    app_ = app_module.create_app(embedder_factory=lambda: FakeEmbedder(), store_factory=FakeStore)
    with TestClient(app_) as c:
        red, blue = _png((255, 0, 0)), _png((0, 0, 255))
        r1 = c.post("/v1/index", params={"case": "cA", "caption": "red square"}, content=red, headers=RAW)
        assert r1.status_code == 200 and len(r1.json()["id"]) == 32
        id_red = r1.json()["id"]
        c.post("/v1/index", params={"case": "cA", "caption": "blue square"}, content=blue, headers=RAW)

        s = c.post("/v1/search/image", params={"case": "cA", "k": 2}, content=red, headers=RAW)
        assert s.status_code == 200
        results = s.json()["results"]
        # identical image -> identical embedding -> self-match first with cosine ~1.0
        assert [r["id"] for r in results][0] == id_red
        assert results[0]["score"] > 0.99

        t = c.post("/v1/search/text", params={"case": "cA", "q": "a red square", "k": 2})
        assert t.status_code == 200 and len(t.json()["results"]) == 2


def test_cases_are_isolated():
    app_ = app_module.create_app(embedder_factory=lambda: FakeEmbedder(), store_factory=FakeStore)
    with TestClient(app_) as c:
        c.post("/v1/index", params={"case": "cA"}, content=_png((255, 0, 0)), headers=RAW)
        c.post("/v1/index", params={"case": "cB"}, content=_png((0, 0, 255)), headers=RAW)
        r = c.post("/v1/search/text", params={"case": "cA", "q": "x", "k": 50})
        assert len(r.json()["results"]) == 1  # cB's image must not leak into cA


def test_client_supplied_id_is_used():
    app_ = app_module.create_app(embedder_factory=lambda: FakeEmbedder(), store_factory=FakeStore)
    with TestClient(app_) as c:
        r = c.post("/v1/index", params={"case": "cA", "id": "my-fixed-id-0001"},
                   content=_png((255, 0, 0)), headers=RAW)
        assert r.status_code == 200 and r.json()["id"] == "my-fixed-id-0001"
        top = c.post("/v1/search/text", params={"case": "cA", "q": "x", "k": 5}).json()["results"][0]
        assert top["id"] == "my-fixed-id-0001"


def test_duplicate_id_rejected():
    app_ = app_module.create_app(embedder_factory=lambda: FakeEmbedder(), store_factory=FakeStore)
    with TestClient(app_) as c:
        c.post("/v1/index", params={"case": "cA", "id": "dup"}, content=_png((255, 0, 0)), headers=RAW)
        r = c.post("/v1/index", params={"case": "cA", "id": "dup"}, content=_png((0, 255, 0)), headers=RAW)
        assert r.status_code == 409


def test_missing_case_rejected():
    app_ = app_module.create_app(embedder_factory=lambda: FakeEmbedder(), store_factory=FakeStore)
    with TestClient(app_) as c:
        assert c.post("/v1/search/text", params={"q": "x"}).status_code == 422
        assert c.post("/v1/index", content=_png((1, 1, 1)), headers=RAW).status_code == 422


def test_index_rejects_garbage():
    app_ = app_module.create_app(embedder_factory=lambda: FakeEmbedder(), store_factory=FakeStore)
    with TestClient(app_) as c:
        r = c.post("/v1/index", params={"case": "cA"}, content=b"not an image", headers=RAW)
        assert r.status_code == 400 and "undecodable" in r.json()["detail"]


def test_persistence_across_restart():
    shared = FakeStore()
    factory = lambda: FakeEmbedder()
    red = _png((255, 0, 0))
    with TestClient(app_module.create_app(embedder_factory=factory, store_factory=lambda: shared)) as c:
        id_red = c.post("/v1/index", params={"case": "cA"}, content=red, headers=RAW).json()["id"]

    # second app instance on the same store must see the persisted vectors (the pgvector
    # equivalent — a fresh process reading the same table — is covered in test_pgstore.py)
    with TestClient(app_module.create_app(embedder_factory=factory, store_factory=lambda: shared)) as c:
        top = c.post("/v1/search/image", params={"case": "cA", "k": 1}, content=red, headers=RAW).json()["results"][0]
        assert top["id"] == id_red and top["score"] > 0.99


def test_delete_case_removes_index():
    store = FakeStore()
    app_ = app_module.create_app(embedder_factory=lambda: FakeEmbedder(), store_factory=lambda: store)
    with TestClient(app_) as c:
        r1 = c.post("/v1/index", params={"case": "cA"}, content=_png((255, 0, 0)), headers=RAW)
        assert len(store.rows) == 1 and list(store.rows)[0] == r1.json()["id"]

        r = c.post("/v1/delete-case", params={"case": "cA"})
        assert r.status_code == 200 and r.json()["deleted"] is True
        assert store.rows == {}  # vectors gone from the store

        # searching the deleted case now sees an empty (fresh) store, not stale vectors
        r = c.post("/v1/search/text", params={"case": "cA", "q": "x", "k": 5})
        assert r.json()["results"] == []

        # deleting again is a no-op the client can detect: unknown case -> 404
        assert c.post("/v1/delete-case", params={"case": "cA"}).status_code == 404


def test_delete_unknown_case_404():
    app_ = app_module.create_app(embedder_factory=lambda: FakeEmbedder(), store_factory=FakeStore)
    with TestClient(app_) as c:
        r = c.post("/v1/delete-case", params={"case": "never-existed"})
        assert r.status_code == 404


def test_busy_returns_503_when_inference_budget_exhausted():
    class SlowEmbedder(FakeEmbedder):
        def encode_text(self, texts):
            time.sleep(0.5)  # hold the only inference slot for a while
            return super().encode_text(texts)

    app_ = app_module.create_app(embedder_factory=lambda: SlowEmbedder(), store_factory=FakeStore,
                                 infer_concurrency=1, queue_timeout=0.2)
    with TestClient(app_) as c:
        first = []

        def hit():
            first.append(c.post("/v1/search/text", params={"case": "cA", "q": "first"}).status_code)

        t = threading.Thread(target=hit)
        t.start()
        time.sleep(0.15)  # first request now holds the only slot (for ~0.5s total)
        r2 = c.post("/v1/search/text", params={"case": "cA", "q": "second"})
        t.join()

    assert first == [200]
    assert r2.status_code == 503
    assert "busy" in r2.json()["detail"]
    assert r2.headers.get("retry-after") == "2"
