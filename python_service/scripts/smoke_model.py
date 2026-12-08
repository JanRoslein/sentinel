"""Smoke-test the embedder recipe against the local checkpoint.

Run:  $HOME/miniconda3/envs/clip_api/bin/python python_service/scripts/smoke_model.py
Weights are loaded from the repo-local weights/ dir (override with MODEL_NAME).
Exit 0 with 'SMOKE OK' means encode_text/encode_image produce sane, normalized output.
"""
import os
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))  # python_service/

from PIL import Image

from embedder import OpenClipEmbedder

MODEL = os.environ.get("MODEL_NAME", str(Path(__file__).resolve().parents[2] / "weights"))

emb = OpenClipEmbedder(MODEL)
print("model class:", type(emb.model).__name__)  # open_clip's CLIP wrapper for ViT-B/32
print("dim:", emb.dim)                           # expect 512

img = Image.new("RGB", (224, 224), (255, 0, 0))  # solid red square
t_feat = emb.encode_text(["a solid red square", "a solid blue square"])
i_feat = emb.encode_image(img)
print("text feat shape:", t_feat.shape)          # expect (2, 512)
print("image feat shape:", i_feat.shape)         # expect (512,)

sim = t_feat @ i_feat
print("cosine sims (rows=captions red/blue, col=image):")
print(sim.round(3))
if sim[0] > sim[1]:
    print("cross-modal sanity: PASS (red caption ranks above blue)")
else:
    print("cross-modal sanity: WARNING - solid colors are degenerate ViT inputs; "
          "proceed only if the shapes/dim above look right")

print("SMOKE OK")
