import numpy as np
import pytest
import torch
from PIL import Image

from embedder import OpenClipEmbedder


class FakeTokenizer:
    """Mimics open_clip.get_tokenizer output: [n, context_length] long tensor."""
    def __call__(self, texts):
        return torch.zeros(len(texts), 77, dtype=torch.long)


class FakePreprocess:
    """Mimics the eval transform: PIL -> [3, 224, 224] float tensor (RGB only)."""
    def __call__(self, image):
        assert image.mode == "RGB"
        return torch.randn(3, 224, 224)


class FakeModel:
    """Duck-typed stand-in for the loaded checkpoint (no weights)."""

    def to(self, device):
        return self

    def eval(self):
        return self

    def encode_text(self, ids):
        # unnormalized on purpose — the wrapper must normalize
        return torch.randn(ids.shape[0], 8)

    def encode_image(self, pixels):
        return torch.randn(pixels.shape[0], 8)


def make_embedder():
    emb = OpenClipEmbedder.__new__(OpenClipEmbedder)  # skip __init__: no weights in unit tests
    emb.model = FakeModel()
    emb.tokenizer = FakeTokenizer()
    emb.preprocess = FakePreprocess()
    emb.device = torch.device("cpu")
    emb._dim = None
    return emb


def test_resolve_checkpoint_finds_safetensors_in_dir(tmp_path):
    (tmp_path / "open_clip_model.safetensors").write_bytes(b"x")
    got = OpenClipEmbedder._resolve_checkpoint(str(tmp_path))
    assert got == str(tmp_path / "open_clip_model.safetensors")


def test_resolve_checkpoint_accepts_direct_file(tmp_path):
    f = tmp_path / "ckpt.bin"
    f.write_bytes(b"x")
    assert OpenClipEmbedder._resolve_checkpoint(str(f)) == str(f)


def test_resolve_checkpoint_rejects_empty_dir(tmp_path):
    with pytest.raises(FileNotFoundError):
        OpenClipEmbedder._resolve_checkpoint(str(tmp_path))


def test_dim_comes_from_model():
    assert make_embedder().dim == 8


def test_encode_text_returns_normalized_batch():
    emb = make_embedder()
    out = emb.encode_text(["a cat", "a dog"])
    assert out.shape == (2, 8)
    assert out.dtype == np.float32
    assert np.allclose(np.linalg.norm(out, axis=1), 1.0, atol=1e-5)


def test_encode_image_returns_single_normalized_vector():
    emb = make_embedder()
    out = emb.encode_image(Image.new("RGB", (32, 32), (1, 2, 3)))
    assert out.shape == (8,)
    assert np.linalg.norm(out) == pytest.approx(1.0, abs=1e-5)


def test_encode_image_converts_non_rgb():
    emb = make_embedder()
    out = emb.encode_image(Image.new("L", (32, 32), 7))
    assert out.shape == (8,)


def test_pick_device_prefers_cuda_when_available(monkeypatch):
    import embedder as emb_mod
    monkeypatch.setattr(emb_mod.torch.cuda, "is_available", lambda: True)
    assert str(emb_mod.pick_device()) == "cuda"


def test_pick_device_falls_back_to_cpu(monkeypatch):
    import embedder as emb_mod
    monkeypatch.setattr(emb_mod.torch.cuda, "is_available", lambda: False)
    assert str(emb_mod.pick_device()) == "cpu"


def test_pick_device_honors_explicit_override(monkeypatch):
    import embedder as emb_mod
    monkeypatch.setattr(emb_mod.torch.cuda, "is_available", lambda: True)
    assert str(emb_mod.pick_device("cpu")) == "cpu"
