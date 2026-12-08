#!/usr/bin/env python3
"""Universality probe for PyTorch CUDA wheels (no GPU required).

torch.cuda.get_arch_list() returns [] without an NVIDIA driver, and CUDA 12.8+ fatbins no
longer expose per-image compute capabilities in a stable form — so this script reads what nvcc
actually compiled: the gencode specs embedded in libtorch_cuda.so's build metadata (e.g.
"-gencode;arch=compute_50,code=sm_50").

Usage:
    python3 scripts/check_gpu_wheel.py [path/to/libtorch_cuda.so] [--require=sm_50,sm_120]

Exit 0 if all --require arches are present (default: none required — just report).
"""
import os
import re
import sys


def main():
    args = [a for a in sys.argv[1:] if not a.startswith("--")]
    req_raw = next((a.split("=", 1)[1] for a in sys.argv[1:] if a.startswith("--require=")), "")
    required = {int(x.replace("sm_", "")) for x in req_raw.split(",") if x}

    import torch
    path = args[0] if args else os.path.join(os.path.dirname(torch.__file__), "lib", "libtorch_cuda.so")
    print(f"probing: {path}")
    with open(path, "rb") as f:
        blob = f.read()

    archs = sorted({int(m) for m in re.findall(rb"code=sm_(\d+)", blob)})
    names = [f"sm_{a}" for a in archs]
    print(f"compiled architectures: {', '.join(names) if names else '(none found — not a CUDA build?)'}")

    missing = sorted(required - set(archs))
    if required and not missing:
        print("PROBE PASS: all required arches present (" + ", ".join(f"sm_{a}" for a in sorted(required)) + ")")
        return 0
    if missing:
        print("FAIL: missing required arches: " + ", ".join(f"sm_{a}" for a in missing))
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
