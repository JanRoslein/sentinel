#!/usr/bin/env python3
"""Mixed-workload load test against the public Go API (:8080).

Usage:  loadtest.py [base_url] [total_requests] [parallelism]
Workload mix: 50% text search, 25% image search, 25% index (fresh red PNG each run),
all on one case created for the run. Auth is a bearer API token — the same path an
external pipeline uses (no cookie/CSRF state shared between workers).

Prints wall time, throughput, p50/p95/max latency and non-2xx counts.
Run with the conda env python (needs PIL): $HOME/miniconda3/envs/clip_api/bin/python scripts/loadtest.py
"""
import concurrent.futures
import json
import os
import statistics
import sys
import tempfile
import time
import urllib.error
import urllib.request

BASE = sys.argv[1] if len(sys.argv) > 1 else "http://127.0.0.1:8080"
TOTAL = int(sys.argv[2]) if len(sys.argv) > 2 else 48
PAR = int(sys.argv[3]) if len(sys.argv) > 3 else 8

from PIL import Image  # noqa: E402

PNG_PATH = os.path.join(tempfile.gettempdir(), "loadtest_red.png")
Image.new("RGB", (224, 224), (255, 0, 0)).save(PNG_PATH)
with open(PNG_PATH, "rb") as f:
    PNG_BYTES = f.read()

OFFICER_ID = "999002"
PASSWORD = "0hxCshkEQY1cUQ58"


def http(method: str, url: str, data=None, headers=None) -> tuple[int, bytes]:
    req = urllib.request.Request(url, data=data, method=method, headers=headers or {})
    try:
        with urllib.request.urlopen(req, timeout=120) as resp:
            return resp.status, resp.read()
    except urllib.error.HTTPError as e:
        return e.code, e.read()


def multipart(fields: dict, file_bytes: bytes, filename="x.png") -> tuple[bytes, str]:
    boundary = "----loadtestboundary"
    body = b""
    for k, v in fields.items():
        body += (f"--{boundary}\r\nContent-Disposition: form-data; name=\"{k}\"\r\n\r\n{v}\r\n").encode()
    body += (f"--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"{filename}\"\r\n"
             f"Content-Type: image/png\r\n\r\n").encode() + file_bytes + b"\r\n"
    body += f"--{boundary}--\r\n".encode()
    return body, f"multipart/form-data; boundary={boundary}"


def setup() -> tuple[dict, str]:
    """Login (registering on first run), mint an API token, create a case."""
    code, body = http("POST", f"{BASE}/api/auth/login",
                      json.dumps({"officer_id": OFFICER_ID, "password": PASSWORD}).encode(),
                      {"Content-Type": "application/json"})
    if code == 401:  # first run on a fresh DB — open registration creates the account
        code, body = http("POST", f"{BASE}/api/auth/register",
                          json.dumps({"officer_id": OFFICER_ID, "name": "Load Test", "password": PASSWORD}).encode(),
                          {"Content-Type": "application/json"})
    if code not in (200, 201):
        sys.exit(f"auth failed: {code} {body[:200]}")

    # raw login call so we can read the Set-Cookie header + csrf token
    req = urllib.request.Request(f"{BASE}/api/auth/login",
                                 data=json.dumps({"officer_id": OFFICER_ID, "password": PASSWORD}).encode(),
                                 method="POST", headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(req) as resp:
        cookie = resp.headers.get("Set-Cookie", "").split(";", 1)[0]
        csrf = json.loads(resp.read())["csrf_token"]

    code, body = http("POST", f"{BASE}/api/v1/tokens",
                      json.dumps({"name": "loadtest"}).encode(),
                      {"Content-Type": "application/json", "Cookie": cookie, "X-CSRF-Token": csrf})
    if code != 201:
        sys.exit(f"token create failed: {code} {body[:200]}")
    token = json.loads(body)["token"]

    H = {"Authorization": f"Bearer {token}"}
    code, body = http("POST", f"{BASE}/api/v1/cases", json.dumps({"name": "loadtest-case"}).encode(),
                      {"Content-Type": "application/json", **H})
    if code != 201:
        sys.exit(f"case create failed: {code} {body[:200]}")
    case_id = json.loads(body)["case"]["id"]
    return H, case_id


def job(i: int, H: dict, case_id: str) -> tuple[str, int, float]:
    kind = "index" if i % 4 == 3 else ("imgsearch" if i % 4 == 2 else "text")
    t0 = time.perf_counter()
    if kind == "text":
        status, _ = http("GET", f"{BASE}/api/v1/cases/{case_id}/search/text?q=a%20solid%20red%20square&k=5", headers=H)
    else:
        fields = {"caption": f"load test {i}"} if kind == "index" else {"k": "5"}
        body, ctype = multipart(fields, PNG_BYTES)
        path = f"{BASE}/api/v1/cases/{case_id}/index" if kind == "index" else f"{BASE}/api/v1/cases/{case_id}/search/image"
        status, _ = http("POST", path, body, {**H, "Content-Type": ctype})
    return kind, status, (time.perf_counter() - t0) * 1000


def main():
    H, case_id = setup()
    latencies: dict[str, list[float]] = {"text": [], "imgsearch": [], "index": []}
    errors: dict[str, int] = {}
    t0 = time.perf_counter()
    with concurrent.futures.ThreadPoolExecutor(max_workers=PAR) as ex:
        for kind, status, ms in ex.map(lambda i: job(i, H, case_id), range(TOTAL)):
            latencies[kind].append(ms)
            ok = status == 201 if kind == "index" else status == 200
            if not ok:
                errors[f"{kind}:{status}"] = errors.get(f"{kind}:{status}", 0) + 1
    wall = time.perf_counter() - t0

    print(f"workload: {TOTAL} requests, parallelism={PAR}, base={BASE}")
    print(f"wall: {wall:.2f}s   throughput: {TOTAL / wall:.1f} req/s")
    for kind in ("text", "imgsearch", "index"):
        v = sorted(latencies[kind])
        if not v:
            continue
        p50, p95, mx = statistics.median(v), v[int(0.95 * (len(v) - 1))], max(v)
        print(f"  {kind:<10} n={len(v):<3} mean={statistics.mean(v):7.1f}ms "
              f"p50={p50:7.1f}ms p95={p95:7.1f}ms max={mx:8.1f}ms")
    if errors:
        print(f"  ERRORS: {errors}")
    else:
        print("  errors: none")

    # best-effort cleanup: delete the case (cascades images + embeddings)
    http("DELETE", f"{BASE}/api/v1/cases/{case_id}", headers=H)


if __name__ == "__main__":
    main()
