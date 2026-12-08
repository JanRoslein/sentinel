"""Tests for the pgvector-backed store (replaces the FAISS VectorStore).

Run against a real Postgres with the vector extension via scripts/test_db.sh, which
exports SENTINEL_TEST_DSN; skipped when run without it (same convention as the Go
store tests). Tests share one table and truncate between cases — pytest runs this file
serially, so no per-test schema isolation is needed.
"""
import os
import threading

import numpy as np
import psycopg
import pytest

from pgstore import PgVectorStore


def _base_dsn() -> str:
    dsn = os.environ.get("SENTINEL_TEST_DSN")
    if not dsn:
        pytest.skip("SENTINEL_TEST_DSN not set — run via scripts/test_db.sh")
    return dsn


@pytest.fixture(scope="session")
def base_store():
    st = PgVectorStore(_base_dsn())
    st.ensure_schema()
    yield st
    st.close()


@pytest.fixture()
def store(base_store):
    with psycopg.connect(_base_dsn()) as conn:
        conn.execute("TRUNCATE embeddings")
    return base_store


def _unit(*coords) -> np.ndarray:
    v = np.array(coords, dtype=np.float32)
    return v / np.linalg.norm(v)


def test_ensure_schema_is_idempotent(store):
    store.ensure_schema()
    store.ensure_schema()  # second run must be a no-op, not an error


def test_add_and_search_returns_cosine_ordering(store):
    store.ensure_schema()
    s = "caseA"
    a, b, c = _unit(1, 0), _unit(0.6, 0.8), _unit(-1, 0)
    store.add(s, "a", a, {"caption": "red square"})
    store.add(s, "b", b, {})
    store.add(s, "c", c, {})

    res = store.search(s, a, k=3)
    assert [r[0] for r in res] == ["a", "b", "c"]
    scores = {i: sc for i, sc, _cap in res}
    assert scores["a"] == pytest.approx(1.0, abs=1e-5)
    assert scores["b"] == pytest.approx(0.6, abs=1e-5)
    assert scores["c"] == pytest.approx(-1.0, abs=1e-5)


def test_cases_are_isolated(store):
    store.ensure_schema()
    store.add("caseA", "a", _unit(1, 0), {})
    store.add("caseB", "b", _unit(0, 1), {})
    res = store.search("caseA", _unit(1, 0), k=50)
    assert [r[0] for r in res] == ["a"]  # caseB's vector must not leak into caseA


def test_duplicate_id_rejected(store):
    store.ensure_schema()
    store.add("caseA", "dup", _unit(1, 0), {})
    with pytest.raises(ValueError):
        store.add("caseA", "dup", _unit(0, 1), {})


def test_search_empty_case_returns_empty_list(store):
    store.ensure_schema()
    assert store.search("never-indexed", _unit(1, 0), k=5) == []


def test_delete_case_removes_rows_and_reports_count(store):
    store.ensure_schema()
    store.add("caseA", "a", _unit(1, 0), {})
    store.add("caseA", "b", _unit(0, 1), {})
    assert store.delete_case("caseA") == 2
    assert store.search("caseA", _unit(1, 0), k=5) == []
    assert store.delete_case("unknown-case") == 0


def test_persistence_across_instances(store):
    """No in-memory state: a fresh store on the same DSN sees everything."""
    store.ensure_schema()
    store.add("caseA", "a", _unit(1, 0), {"caption": "kept"})

    other = PgVectorStore(_base_dsn())
    try:
        res = other.search("caseA", _unit(1, 0), k=1)
        assert len(res) == 1 and res[0][0] == "a"
        assert res[0][2] == "kept"  # caption survives the round trip
    finally:
        other.close()


def test_concurrent_adds_are_safe(store):
    """Regression guard for the FAISS era's save race (two concurrent /v1/index calls
    consumed each other's temp file -> 500 + lost vectors). Postgres must absorb
    fully concurrent adds with no errors and no lost rows."""
    store.ensure_schema()
    case = "caseA"
    errors: list[BaseException] = []

    def worker(n0: int):
        try:
            for i in range(25):
                v = np.random.default_rng(n0 * 100 + i).standard_normal(4)
                store.add(case, f"w{n0}-{i}", v / np.linalg.norm(v), {})
        except BaseException as exc:  # noqa: BLE001 - re-raised below via errors list
            errors.append(exc)

    threads = [threading.Thread(target=worker, args=(n,)) for n in range(8)]
    for t in threads:
        t.start()
    for t in threads:
        t.join()

    assert not errors, f"concurrent adds raised: {errors[:3]}"
    res = store.search(case, _unit(1, 0, 0, 0), k=200)
    assert len(res) == 200  # nothing lost to the concurrency
