"""Postgres-backed vector store on the pgvector extension (replaces the FAISS VectorStore).

One shared `embeddings` table for all cases, partitioned by case_id: vectors never mix
between cases in storage or search. Cosine similarity via pgvector's `<=>` operator —
the embedder L2-normalizes every vector anyway, so 1 - distance == cosine.

Why Postgres instead of a sidecar index file: the store is now transactional with the
rest of the system (case deletion cascades in one statement), the embedder service is
stateless (no volume to mount, no load-on-startup, restarts are free), and concurrent
adds serialize through MVCC — the temp-file save race that corrupted FAISS indexes is
gone by construction. Flat scan per case is sub-millisecond at demo scale; if a single
case ever grows past ~50k vectors, add an HNSW index on (vector) without changing this
interface.

Thread safety: psycopg's ConnectionPool is thread-safe; every operation runs in its own
short transaction, so the store can be shared across uvicorn's threadpool as-is.
"""
from __future__ import annotations

import threading

import numpy as np
from psycopg_pool import ConnectionPool


def _vec_literal(v) -> str:
    """pgvector text format `[x,y,z]` at full float precision."""
    arr = np.asarray(v, dtype=np.float32).ravel()
    return "[" + ",".join(repr(float(x)) for x in arr) + "]"


class PgVectorStore:
    def __init__(self, dsn: str, pool_max: int = 8):
        self._dsn = dsn
        self._pool_max = max(1, pool_max)
        self._pool: ConnectionPool | None = None
        self._pool_lock = threading.Lock()

    def _get_pool(self) -> ConnectionPool:
        # Lazy open so the app's startup retry loop can wrap the first connection.
        if self._pool is None:
            with self._pool_lock:
                if self._pool is None:
                    self._pool = ConnectionPool(
                        conninfo=self._dsn, min_size=1, max_size=self._pool_max, open=True,
                        # Fail fast when the DB is down instead of retrying silently for 30s.
                        kwargs={"connect_timeout": 5})
        return self._pool

    def ensure_schema(self) -> None:
        """Idempotent DDL — safe on fresh and pre-existing volumes alike."""
        with self._get_pool().connection() as conn:
            # Pin the extension (and its `vector` type) to public so it survives no matter
            # which search_path a connection carries.
            conn.execute("CREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA public")
            conn.execute("""
                CREATE TABLE IF NOT EXISTS embeddings (
                    -- text, not uuid: Go supplies UUIDs today, but client-supplied ids are
                    -- part of the wire contract and were never restricted to UUID format.
                    id text PRIMARY KEY,
                    case_id text NOT NULL,
                    caption text NOT NULL DEFAULT '',
                    vector vector NOT NULL,
                    created_at timestamptz NOT NULL DEFAULT now()
                )""")
            conn.execute(
                "CREATE INDEX IF NOT EXISTS embeddings_case_idx ON embeddings (case_id)")

    def add(self, case_id: str, id: str, vector, meta: dict | None = None) -> None:
        with self._get_pool().connection() as conn:
            cur = conn.execute(
                "INSERT INTO embeddings (id, case_id, caption, vector) "
                "VALUES (%s, %s, %s, %s::vector) ON CONFLICT (id) DO NOTHING",
                (id, case_id, (meta or {}).get("caption", ""), _vec_literal(vector)))
        if cur.rowcount == 0:
            raise ValueError(f"duplicate id {id!r}")

    def search(self, case_id: str, vector, k: int) -> list[tuple[str, float, str]]:
        """Return [(id, score, caption), ...] sorted by descending cosine similarity."""
        if k <= 0:
            return []
        lit = _vec_literal(vector)
        with self._get_pool().connection() as conn:
            rows = conn.execute(
                "SELECT id, caption, 1 - (vector <=> %s::vector) AS score "
                "FROM embeddings WHERE case_id = %s "
                "ORDER BY vector <=> %s::vector LIMIT %s",
                (lit, case_id, lit, k)).fetchall()
        return [(str(r[0]), float(r[2]), r[1]) for r in rows]

    def delete_case(self, case_id: str) -> int:
        """Delete all of a case's vectors; returns the number removed (0 = unknown case)."""
        with self._get_pool().connection() as conn:
            cur = conn.execute("DELETE FROM embeddings WHERE case_id = %s", (case_id,))
        return cur.rowcount

    def ping(self) -> bool:
        """True iff Postgres answers SELECT 1 (used by /healthz)."""
        try:
            with self._get_pool().connection() as conn:
                conn.execute("SELECT 1")
            return True
        except Exception:  # noqa: BLE001 - health probe reports, never raises
            return False

    def close(self) -> None:
        if self._pool is not None:
            self._pool.close()
            self._pool = None
