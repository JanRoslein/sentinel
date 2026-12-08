"""One-shot migration: re-embed every stored image with the CURRENT model.

Run this after swapping the checkpoint in weights/ (e.g. SigLIP -> OpenCLIP ViT-B/32): vectors
computed by a different model live in an incompatible space, so text search against old
rows would return garbage scores until they are recomputed.

Usage:
    DATABASE_URL='postgres://...' DATA_DIR=$PWD/data MODEL_NAME=$PWD/weights \
        python python_service/scripts/reembed_all.py

Reads every (embeddings.id, images.filename) pair, re-encodes the file from disk with the
current model, and UPDATEs the vector in place. Rows whose file is missing are reported
and skipped (their DB rows stay as-is; delete them via the API if unwanted).
"""
from __future__ import annotations

import os
import sys

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))  # python_service/

import psycopg
from PIL import Image

from embedder import OpenClipEmbedder
from pgstore import _vec_literal


def main() -> int:
    dsn = os.environ.get("DATABASE_URL")
    if not dsn:
        print("DATABASE_URL is required", file=sys.stderr)
        return 2
    data_dir = os.environ.get("DATA_DIR", "data")
    model_name = os.environ.get("MODEL_NAME", str(os.path.join(os.getcwd(), "weights")))

    emb = OpenClipEmbedder(model_name)
    print(f"model loaded: dim={emb.dim}")

    with psycopg.connect(dsn) as conn:
        rows = conn.execute(
            """SELECT e.id, e.case_id, i.filename
               FROM embeddings e JOIN images i ON i.id = e.id
               ORDER BY e.case_id, e.created_at""").fetchall()
    print(f"{len(rows)} stored image(s) to re-embed")

    ok = missing = failed = 0
    with psycopg.connect(dsn) as conn:
        for img_id, case_id, filename in rows:
            path = os.path.join(data_dir, "cases", case_id, "images", filename)
            if not os.path.exists(path):
                print(f"  SKIP (file missing): {img_id} -> {path}")
                missing += 1
                continue
            try:
                vec = _vec_literal(emb.encode_image(Image.open(path)))
                conn.execute("UPDATE embeddings SET vector=%s::vector WHERE id=%s", (vec, img_id))
                ok += 1
                print(f"  OK: {img_id} ({filename})")
            except Exception as e:  # keep going; report at the end
                failed += 1
                print(f"  FAIL: {img_id}: {e}")
        conn.commit()

    print(f"done: {ok} re-embedded, {missing} missing file(s), {failed} failed")
    return 0 if failed == 0 else 1


if __name__ == "__main__":
    raise SystemExit(main())
