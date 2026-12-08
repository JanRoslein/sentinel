"""OpenCLIP embedding wrapper: images and text into one L2-normalized space.

Model: ViT-B/32 pretrained on LAION-2B (laion/CLIP-ViT-B-32-laion2B-s34b-b79K), loaded via
open_clip from a local checkpoint file — no HuggingFace access needed at runtime.
"""
from __future__ import annotations

import os

import numpy as np
import torch
from PIL import Image
import open_clip


def pick_device(override: str | None = None) -> torch.device:
    """Explicit override wins; otherwise cuda if available, else cpu.

    Kept as a pure function so device selection is unit-testable without a GPU.
    """
    return torch.device(override or ("cuda" if torch.cuda.is_available() else "cpu"))


class OpenClipEmbedder:
    """Loads an OpenCLIP ViT-B/32 checkpoint and produces L2-normalized float32 embeddings."""

    ARCH = "ViT-B-32"  # model family; the checkpoint in weights/ is this architecture

    def __init__(self, model_path: str = "weights", device: str | None = None):
        # One core per forward pass. Cross-request parallelism comes from the app's bounded
        # inference queue (one request thread per core), NOT from intra-op threading: with
        # PyTorch's default (all cores spawned per op) and N concurrent requests, the CPU is
        # oversubscribed Nx-fold and throughput collapses under load (measured in baseline).
        torch.set_num_threads(int(os.environ.get("TORCH_NUM_THREADS", "1")))
        self.device = pick_device(device)
        checkpoint = self._resolve_checkpoint(model_path)
        # pretrained=<local file> keeps loading fully offline (no hub lookup).
        self.model, _, self.preprocess = open_clip.create_model_and_transforms(
            self.ARCH, pretrained=checkpoint)
        self.model.to(self.device).eval()
        self.tokenizer = open_clip.get_tokenizer(self.ARCH)
        self._dim: int | None = None

    @staticmethod
    def _resolve_checkpoint(model_path: str) -> str:
        """Accept a directory (repo weights/ layout) or a direct checkpoint file."""
        if os.path.isdir(model_path):
            for name in ("open_clip_model.safetensors", "open_clip_pytorch_model.bin"):
                candidate = os.path.join(model_path, name)
                if os.path.isfile(candidate):
                    return candidate
            raise FileNotFoundError(f"no open_clip checkpoint found in {model_path}")
        if not os.path.isfile(model_path):
            raise FileNotFoundError(f"checkpoint not found: {model_path}")
        return model_path

    @property
    def dim(self) -> int:
        # Probed, not read from a config attr: open_clip exposes no stable embed_dim on the
        # wrapper across versions/architectures; one tiny forward is architecture-proof.
        if self._dim is None:
            with torch.no_grad():
                self._dim = int(self.model.encode_text(self.tokenizer(["probe"])).shape[1])
        return self._dim

    @staticmethod
    def _normalize(t: torch.Tensor) -> np.ndarray:
        t = t / t.norm(p=2, dim=-1, keepdim=True).clamp_min(1e-12)
        return t.detach().cpu().numpy().astype(np.float32)

    @torch.no_grad()
    def encode_text(self, texts: list[str]) -> np.ndarray:
        """[n, dim] float32, L2-normalized. open_clip pads/truncates to context length 77."""
        ids = self.tokenizer(texts).to(self.device)
        return self._normalize(self.model.encode_text(ids))

    @torch.no_grad()
    def encode_image(self, image: Image.Image) -> np.ndarray:
        """[dim] float32, L2-normalized. Uses the checkpoint's training-time preprocessing."""
        if image.mode != "RGB":
            image = image.convert("RGB")
        pixels = self.preprocess(image).unsqueeze(0).to(self.device)
        return self._normalize(self.model.encode_image(pixels))[0]

    @torch.no_grad()
    def warmup(self) -> None:
        """Run one dummy forward pass per tower so the first real request is fast.

        The cold first call pays allocator/kernel-init cost (~3x slower, measured); doing it
        at startup moves that latency out of the user's critical path.
        """
        self.model.encode_image(torch.zeros(1, 3, 224, 224, device=self.device))
        self.model.encode_text(self.tokenizer(["warmup"]).to(self.device))
