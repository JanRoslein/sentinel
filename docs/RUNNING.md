# Running Sentinel — user guide (English)

A step-by-step guide for running Sentinel on your own computer and using it from scripts.
Written so that you do **not** need to be a programmer — every command is copy-pasteable,
and each step says what you should see afterwards.

- [What you will get](#what-you-will-get)
- [1. Before you start](#1-before-you-start)
- [2. Install Docker (per platform)](#2-install-docker-per-platform)
  - [macOS](#macos) · [Linux](#linux) · [Windows (WSL2 + Docker or Podman)](#windows-wsl2--docker-or-podman)
- [3. Start the app](#3-start-the-app)
- [4. Using the web application](#4-using-the-web-application)
- [5. The REST API for your own scripts](#5-the-rest-api-for-your-own-scripts)
- [6. Updating, stopping, and data safety](#6-updating-stopping-and-data-safety)
- [7. Troubleshooting](#7-troubleshooting)
- [8. Native Windows deployment (no Docker / WSL2)](#8-native-windows-deployment-no-docker--wsl2)

---

## What you will get

Sentinel is a **multimodal image search** tool: you index photos into cases, then find them
by typing what you are looking for ("red sedan, harbor entrance") or by uploading an example
photo. It runs entirely on your machine (or one internal server) — no cloud, no internet
needed at runtime.

After the steps below you will have:

- a **web application** in your browser at `http://localhost:8080` (the UI), and
- a **REST API** on the same address that you can call from your own scripts (`curl`, Python, …).

Everything runs inside small isolated programs called **containers**, managed by one tool:
**Docker**. You never install the application's dependencies yourself — Docker does it for you.

---

## 1. Before you start

You need three things:

| # | What | How to check / get it |
|---|------|-----------------------|
| 1 | A computer with at least **8 GB RAM** and ~5 GB free disk space (the model weights are ~0.6 GB, the Docker images a few GB) | — |
| 2 | The **Sentinel repository folder** on your machine (e.g. `~/sentinel` or `C:\Users\you\sentinel`) | You should see files like `docker-compose.yml`, `README.md`, and a folder named `weights/` inside it |
| 3 | **Docker** installed (next chapter) | In a terminal: `docker compose version` must print a version number |

> **Windows machine without Docker / WSL2?** Skip chapters 2–3 and go straight to
> [chapter 8](#8-native-windows-deployment-no-docker--wsl2) — the native bundle runs everything from
> one folder, no containers or virtualization.

> ⚠️ **Important — the model weights.** The file `weights/open_clip_model.safetensors`
> (~605 MB) is **not part of the git repository** (it is too large). It must be copied into
> the `weights/` folder before the first start. If it is missing, the app starts but shows an
> error like `no open_clip checkpoint found`. Get the file from your project administrator.

---

## 2. Install Docker (per platform)

Pick **one** section that matches your operating system. When you are done, verify with:

```bash
docker compose version
```

You should see something like `Docker Compose version v2.x.y`. If the command is not found,
close and reopen your terminal first; if it still fails, re-read the steps for your platform.

### macOS

1. Install Docker Desktop — either in a Terminal:
   ```bash
   brew install --cask docker        # requires Homebrew (https://brew.sh)
   ```
   or download the `.dmg` from <https://www.docker.com/products/docker-desktop/> and drag
   Docker into Applications.
2. Open **Docker Desktop** from your Applications folder. On first launch it asks for
   permission to install a virtual machine — allow it (this is normal; containers need a
   small Linux environment inside macOS).
3. Wait until the whale icon in the menu bar stops animating and shows
   **"Docker Desktop is running"**.
4. Verify: open Terminal (`Cmd+Space` → type `terminal`) and run `docker compose version`.

> Alternatives: **OrbStack** or **Colima** are lighter Docker engines for macOS that also work
> with this project, but the steps below assume Docker Desktop because it is the most common.

### Linux

1. Install Docker Engine (works on Ubuntu/Debian and most other distributions):
   ```bash
   curl -fsSL https://get.docker.com | sh
   ```
2. Allow your user to run Docker without `sudo` every time:
   ```bash
   sudo usermod -aG docker $USER
   ```
3. **Log out and log back in** (or reboot) so the new group membership takes effect.
4. Verify:
   ```bash
   docker compose version
   ```

> **Podman instead of Docker?** Podman is a drop-in alternative that runs containers without
> a daemon. Install it from your distribution's package manager (`sudo apt install podman`),
> plus the compose bridge `pipx install podman-compose`. Then replace every
> `docker compose …` command in this guide with `podman compose …`. The basic three-service
> stack works; the optional GPU override file is not supported by podman-compose.

### Windows (WSL2 + Docker or Podman)

Windows cannot run Linux containers natively — it needs a small Linux system called **WSL2**
(Windows Subsystem for Linux). Install WSL2 first, then Docker on top of it.

#### Step A — install or update WSL2

Open **PowerShell as Administrator** (right-click the Start button → "Terminal (Administrator)"
or "Windows PowerShell (Administrator)") and run:

```powershell
wsl --install
```

- This installs WSL2 with Ubuntu by default. If you already have WSL2, this command upgrades it.
- **Restart your computer** when asked. After the restart, a blue window opens asking you to
  create an Ubuntu username and password — do that (this is your Linux login, separate from Windows).

Check what version you are on:

```powershell
wsl --version
```

If it says WSL2 is out of date or fails with errors, update the engine:

```powershell
wsl --update
```

> **Troubleshooting WSL:** if `wsl --install` complains about virtualization, enable it in your
> computer's BIOS/UEFI settings (look for "Intel VT-x" or "AMD-V"). You can check whether it is
> on via Task Manager → Performance → CPU → bottom-right: "Virtualization: Enabled".

#### Step B — install Docker Desktop (recommended)

1. Download the installer from <https://www.docker.com/products/docker-desktop/> and run it.
2. In Docker Desktop **Settings → General**, make sure **"Use the WSL 2 based engine"** is ticked.
3. Start Docker Desktop and wait for "Docker Desktop is running".
4. Verify in PowerShell:
   ```powershell
   docker compose version
   ```

> 💡 **Performance tip (important on Windows):** keep the Sentinel folder **inside your WSL2
> home directory**, not on a Windows drive. Files that live on `C:\` are much slower for
> containers to read, and the app reads the 0.6 GB model file at every start. To move it:
> in the Ubuntu window run `cp -r /mnt/c/Users/you/sentinel ~/sentinel`, then always work from
> `~/sentinel` (open it with `cd ~ && cd sentinel`).

#### Step C — alternative: Podman on Windows

If you prefer Podman over Docker Desktop:

1. In the Ubuntu window, install Podman and the compose bridge:
   ```bash
   sudo apt update && sudo apt install -y podman
   pipx install podman-compose        # or: sudo apt install -y python3-pip && pip3 install --user podman-compose
   ```
2. Verify in Ubuntu (not PowerShell): `podman compose version`.
3. Use `podman compose …` instead of `docker compose …` everywhere below.

---

## 3. Start the app

All commands in this chapter are run **inside the Sentinel folder**. Open a terminal on your
platform and go there first:

| Platform | Command to open the right place |
|----------|--------------------------------|
| macOS / Linux | `cd ~/sentinel` (or wherever your folder is) |
| Windows + Docker Desktop | PowerShell: `cd C:\Users\you\sentinel` — or, if you followed the tip above, use the Ubuntu window and `cd ~/sentinel` |

**Step 1 — create the configuration file.** The app needs a password for its internal
database. Copy the example config and change the password to something strong:

```bash
cp .env.example .env
```

Then open `.env` in any text editor (on Windows: right-click → Open with → Notepad) and set:

```
POSTGRES_PASSWORD=<your-password>
```

> ⚠️ Do this **before the first start**. Changing it later requires wiping all data.

**Step 2 — build and start.** This downloads a few images and builds the app on the very
first run (5–15 minutes depending on your connection; afterwards it takes seconds):

```bash
docker compose up -d --build
```

You should see lines ending in `Started` for three services: `db`, `embedder`, `api`.

**Step 3 — check that everything is alive.** In a *second* terminal window (or the same one,
after pressing Enter):

```bash
curl http://localhost:8080/healthz
```

Expected answer:

```json
{"status":"ok","embedder":"up","db":"up"}
```

> On **Windows PowerShell**, plain `curl` behaves differently — use `curl.exe` instead, or skip
> this step entirely and just open the browser (next step). If the app is up, the page loads.

**Step 4 — open the application.** In your browser go to:

```
http://localhost:8080
```

You will see a login screen with two tabs: **Sign in** and **Create account**.

- On a fresh installation use **Create account**: enter any **6-digit officer ID**, your name,
  and a password of at least 8 characters. The very first account becomes the **administrator**
  (it can create accounts for other officers). Later registrations are plain officers.
- Sign in with that account. You are done — welcome to Sentinel!

> Other people on your local network can use the same installation by opening
> `http://<your-computer-ip>:8080` in their browser (find your IP with `ipconfig` on Windows or
> `ip addr` on Linux/macOS). Registration is open by design — this tool is meant for trusted
> internal networks only.

---

## 4. Using the web application

A quick tour of what you can do once signed in:

1. **Create a case** — button at the top-left ("New case"). A case is a private folder of
   evidence photos; nobody else sees it until you share it.
2. **Add images** — open the *Indexing* tab and drag & drop photos (or an entire folder) into
   the drop zone, or use "Choose files". Supported: JPG, JPEG, PNG, WEBP, BMP, TIFF, up to 64 MiB each.
   You will see a single progress bar with counts ("Indexing… 12 / 34") — no per-file list, so
   even folders with thousands of photos stay fast. Failed files are listed below the bar (name + reason).
3. **Search** — open the *Search* tab:
   - type a text query (e.g. "red sedan"), or upload an example photo, then press Search;
   - results show similarity scores from −1 to 1 (higher = more similar); for this model, real
     matches typically score around **0.2–0.4** and the exact same image scores ~1.0;
   - use the **score cutoff** slider to hide weak hits, and *Top N / Bottom N* to review only
     the strongest or weakest results (useful for checking false positives); in *Bottom N*, raise
     the cutoff towards positive scores to drop weak results and see the next lowest-scoring
     images that still match;
   - tick individual results and press **Download selected**, or download every image at or above
     the cutoff as a ZIP.
4. **Share a case** — open the case menu → *Access*. Grant another officer ID (or a whole group)
   the role *editor* (can upload) or *viewer* (can search and download). You can revoke access at any time.
5. **Manage officers (admin only)** — the *Officers* tab lets you create accounts for other
   officers without them registering themselves.
6. **API tokens** — see [chapter 5](#5-the-rest-api-for-your-own-scripts); created in this tab.
7. **Comfort settings** — top-right: a language dropdown (36 European languages) and a light/dark
   theme toggle. Both are remembered per browser.

---

## 5. The REST API for your own scripts

The same server that serves the web UI also speaks a plain HTTP/JSON API on `http://localhost:8080`
(or `http://<server-ip>:8080`). Full contract with every endpoint and error code: [`docs/API.md`](API.md).
This chapter is the practical part for scripting.

### 5.1 Authentication — use a bearer token (recommended)

There are two ways to authenticate; **scripts should always use an API token**:

| | Browser session | Bearer token |
|---|-----------------|--------------|
| How you get it | logging in via the UI | create one in the UI: top-right → **API tokens** → *Create* (give it a name like `my-script`) |
| What you send | cookie + CSRF header on every change | one header: `Authorization: Bearer <token>` |
| Good for | humans using the browser | scripts, pipelines, cron jobs |

The token is shown **exactly once** when created — copy it into your script or a password
manager immediately. It works until you revoke it in the UI; treat it like a password.

### 5.2 The endpoints you will actually use

Base URL below: `http://localhost:8080`. Every example sends the token header — replace
`YOUR_TOKEN` with your real token.

| What | Request |
|------|---------|
| Health check (no auth) | `GET /healthz` |
| List my cases | `GET /api/v1/cases` |
| Create a case | `POST /api/v1/cases` body `{"name":"My case"}` |
| Delete a case (owner only) | `DELETE /api/v1/cases/<case-id>` — removes images, files and vectors |
| List indexed images of a case | `GET /api/v1/cases/<case-id>/images` |
| Index one image | `POST /api/v1/cases/<case-id>/index` (multipart: `file`, optional `caption`) |
| Remove one image | `DELETE /api/v1/cases/<case-id>/images/<image-id>` |
| Text search in a case | `GET /api/v1/cases/<case-id>/search/text?q=red%20sedan&k=5` |
| Image search in a case | `POST /api/v1/cases/<case-id>/search/image` (multipart: `file`, optional `k`) |
| Download images as ZIP | `POST /api/v1/cases/<case-id>/download` body `{"image_ids":["…","…"]}` (max 5000) |

Search results look like this — scores are cosine similarity, sorted best-first:

```json
{"query":"red sedan","results":[{"id":"a9bf886f-…","score":0.267,"caption":""}]}
```

### 5.3 Copy-paste examples (curl)

Create a case and remember its id:

```bash
TOKEN="***"
BASE="http://localhost:8080"

CASE_ID=$(curl -s "$BASE/api/v1/cases" -H "Authorization: Bearer $TOKEN" \
  | python3 -c 'import json,sys; print(json.load(sys.stdin)[0]["id"])')   # or create one:
# curl -s -X POST "$BASE/api/v1/cases" -H "Authorization: Bearer $TOKEN" \
#      -H "Content-Type: application/json" -d '{"name":"Script case"}'
```

Index a photo (with an optional caption):

```bash
curl -s -X POST "$BASE/api/v1/cases/$CASE_ID/index" \
  -H "Authorization: Bearer $TOKEN" \
  -F "file=@/path/to/photo.jpg" -F "caption=red sedan at harbor"
# → {"id":"…","filename":"….jpg","caption":"red sedan at harbor"}
```

Text search (top 5):

```bash
curl -s "$BASE/api/v1/cases/$CASE_ID/search/text?q=red%20sedan&k=5" \
  -H "Authorization: Bearer $TOKEN"
```

Image search with an example photo:

```bash
curl -s -X POST "$BASE/api/v1/cases/$CASE_ID/search/image" \
  -H "Authorization: Bearer $TOKEN" \
  -F "file=@/path/to/example.jpg" -F "k=5"
```

Download the top results as a ZIP (replace the ids):

```bash
curl -s -X POST "$BASE/api/v1/cases/$CASE_ID/download" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"image_ids":["a9bf886f-…","911e9a05-…"]}' -o results.zip
```

### 5.4 A complete Python example

Save as `sentinel_client.py` (needs only the standard library + `requests`: `pip install requests`):

```python
import requests

BASE = "http://localhost:8080"          # or http://<server-ip>:8080 on a shared server
TOKEN = "***"                          # from the UI → API tokens
H = {"Authorization": f"Bearer {TOKEN}"}

# 1) create a case (or use an existing id from GET /api/v1/cases)
case = requests.post(f"{BASE}/api/v1/cases", headers=H, json={"name": "Script case"}).json()["case"]
case_id = case["id"]
print("case:", case_id)

# 2) index a local photo
with open("/path/to/photo.jpg", "rb") as f:
    r = requests.post(f"{BASE}/api/v1/cases/{case_id}/index", headers=H,
                      files={"file": ("photo.jpg", f)}, data={"caption": "red sedan"})
print("indexed:", r.json()["id"])

# 3) text search — print the top hits with their scores
r = requests.get(f"{BASE}/api/v1/cases/{case_id}/search/text",
                 headers=H, params={"q": "red sedan", "k": 5})
for hit in r.json()["results"]:
    print(round(hit["score"], 3), hit["id"], hit["caption"])

# 4) download the best hit as a ZIP
best = [r2["id"] for r2 in requests.get(
    f"{BASE}/api/v1/cases/{case_id}/search/text", headers=H, params={"q": "red sedan", "k": 3}).json()["results"]]
with open("top3.zip", "wb") as out:
    out.write(requests.post(f"{BASE}/api/v1/cases/{case_id}/download",
                            headers=H, json={"image_ids": best}).content)
```

### 5.5 Behaviours your script must handle

- **503 + `Retry-After` header** — the server is busy (many concurrent requests). Wait the given
  number of seconds and retry; do not hammer it.
- **429 + `Retry-After: 60`** — too many failed logins/registrations in 15 minutes (only affects
  login/register, not token-authenticated calls).
- **Scores are cosine similarity in [−1, 1].** For this model, genuine matches usually land at
  ~0.2–0.4 and the identical image at ~1.0 — so a cutoff around 0.15–0.2 is a sensible default
  for "is this really a match?". Tune it on your own material.
- **Case isolation** — search results never cross cases; an id from another case in a download
  request is silently dropped.
- Uploads are capped at **64 MiB per image**; ZIP exports at **5000 images**.

---

## 6. Updating, stopping, and data safety

**Update to the newest version:**

```bash
git pull                       # fetch the new code
docker compose up -d --build   # rebuild + restart; takes a minute or two
```

Your cases, accounts and settings survive — they live in Docker **volumes**, not in the folder.

**Stop (data is kept):**

```bash
docker compose down            # containers stop; next `up` starts everything again with all data intact
```

**Start again later:** just run `docker compose up -d --build` once more.

> ⚠️ **`docker compose down -v` deletes ALL data** — every account, case, image and vector.
> Only use it to reset the installation completely (you will then need a new `.env` password).

Where is my data? In Docker volumes (`sentinel-data` for files, `pg-data` for the database),
managed by Docker itself. Back them up with:

```bash
docker run --rm -v clip_api_sentinel-data:/d -v "$PWD":/backup alpine tar czf /backup/sentinel-files.tar.gz -C /d .
docker run --rm -v clip_api_pg-data:/var/lib/postgresql/data -e POSTGRES_PASSWORD=<password-from-.env> pgvector/pgvector:pg16 pg_dumpall -U sentinel > backup-db.sql
```

(Volume names follow the pattern `<folder-name>_<name>` — e.g. `clip_api_pg-data` when the repo
lives in a folder called `clip_API`. List yours with `docker volume ls`.)

---

## 7. Troubleshooting

| Symptom | What to do |
|---------|-----------|
| `port is already allocated` when starting | Something else uses port 8080 (or 5432/8001). Stop it, or change the published ports in `docker-compose.yml`. |
| Health check says `"embedder":"down"` for a long time | The model loads on first start (~30–60 s). Wait and re-check. If it stays down: `docker compose logs -f embedder` — look for `no open_clip checkpoint found` → the weights file is missing (see chapter 1). |
| Login fails with 429 | More than 5 failed attempts in 15 minutes. Wait one minute (`Retry-After`) and try again, or ask an admin to provision your account via the Officers tab. |
| Windows: `docker` command not found in PowerShell | Docker Desktop is not running (start it), or you installed WSL2 but not Docker — redo chapter 2 Step B. |
| Windows: WSL errors / "not enabled" | Run `wsl --update` as Administrator, reboot; check virtualization is on (Task Manager → Performance → CPU). |
| Windows: very slow first load of the app | Your project folder probably lives on a Windows drive (`C:\…`). Move it into WSL2 home (`~/sentinel`) — see the tip in chapter 2. |
| I changed `POSTGRES_PASSWORD` but nothing happens / login to DB fails | The password is only read when the database volume is created (first start). Changing it later needs a full reset: `docker compose down -v` + new `.env` (**deletes all data**). |
| I want to see what the services are doing | `docker compose logs -f api` or `docker compose logs -f embedder` (Ctrl+C to stop watching). |
| Podman user: GPU override doesn't work | Expected — `podman-compose` does not support NVIDIA device reservations. The CPU stack is fully supported; for GPUs use Docker on that machine. |

**Optional — GPU acceleration.** If your server has an NVIDIA GPU, two compose overrides swap the
embedder to a CUDA build: `docker-compose.gpu-old.yml` (CUDA 12.6) for Maxwell/Pascal/Volta cards
and `docker-compose.gpu-new.yml` (CUDA 13.0) for Turing-and-newer cards — driver branch R580 covers
both eras. See [`docs/ARCHITECTURE.md` §10](ARCHITECTURE.md) for the full matrix, host prerequisites
and verification (`curl localhost:8001/healthz` should then report `"device":"cuda"`).

---

## 8. Native Windows deployment (no Docker / WSL2)

> **Status: new path — not yet verified on a real Windows machine.** The scripts below are written
> and reviewed, but the full flow (setup → first start → search) still has to be run once on an
> actual Windows 10/11 workstation before you rely on it. If something fails, collect the files in
> `logs\` and report them together with what you saw.

Use this path when your machine **cannot** run Docker Desktop / WSL2 (e.g. locked-down forensic
workstations). Everything runs as ordinary Windows programs from a single folder — no containers,
no virtualization, and no administrator rights at runtime.

### 8.1 Which launcher do I need?

| Your hardware | Launcher | What it uses |
|---|---|---|
| No NVIDIA GPU (AMD/Intel only) | `start-sentinel-cpu.bat` | CPU inference |
| NVIDIA Maxwell / Pascal / Volta — compute capability 5.0–7.4 (e.g. GTX 10xx) | `start-sentinel-gpu-old.bat` | CUDA 12.6 wheels |
| NVIDIA Turing or newer — 7.5+ (RTX 20xx and up, through Blackwell) | `start-sentinel-gpu-new.bat` | CUDA 13.0 wheels |

Check your card: Task Manager → **Performance → GPU**, or run `nvidia-smi` in a terminal
(the "compute capability" column). For both GPU eras install an NVIDIA driver from branch
**R580** — it is the last branch that still supports pre-Turing cards and also runs CUDA 13.0, so
one driver serves both launchers.

### 8.2 The bundle folder

Everything lives in ONE folder (e.g. `C:\Sentinel`):

| Item | What it is | Where it comes from |
|---|---|---|
| `sentinel-api.exe` | the Go API + web UI on :8080 | built for Windows (`dist/windows/`) |
| `weights\` | OpenCLIP model checkpoint (~605 MB) | same file as in chapter 1 — from your project administrator |
| `python_service\` | embedder source (FastAPI, :8001) | the repository folder |
| `envs\<variant>\` | embedded Python + torch wheels for your variant | built by `setup-windows-env.bat` (one-time, needs internet) |
| `pg\bin`, `pg\share` | portable PostgreSQL 16 **with the vector extension** | see §8.4 — the only non-trivial piece |
| `start-sentinel-*.bat`, `stop-sentinel.bat`, `sentinel-native-start.bat` | launchers | the repository folder |

At runtime two more folders appear: `data\` (your images) and `pg\data\` (the database), plus
`logs\`. **Back up those three to keep your data.**

### 8.3 One-time setup (on a machine WITH internet access)

1. Copy the repository folder and `sentinel-api.exe` into `C:\Sentinel`.
2. Open a terminal in `C:\Sentinel` and run:
   ```bat
   setup-windows-env.bat cpu        :: or: gpu-old / gpu-new — see 8.1
   ```
   This downloads Python 3.11 and the matching torch wheels (a few GB) into `envs\<variant>\`.
   When it finishes it prints a verification line with the torch version.
3. Obtain `pg\` — see §8.4.

Then copy the whole `C:\Sentinel` folder to the target (air-gapped) machine. No further internet is
ever needed at runtime.

### 8.4 Getting PostgreSQL 16 + pgvector for Windows (`pg\`)

The Docker path gets this for free from the `pgvector/pgvector:pg16` image; natively you must place
a PostgreSQL 16 installation **with the `vector` extension installed** into `C:\Sentinel\pg\`, so
that `pg\bin\initdb.exe`, `pg_ctl.exe`, … and `pg\share\extension\vector*` exist.

Options, in order of preference for a forensic environment:

1. **Build pgvector from the official source** ([github.com/pgvector/pgvector](https://github.com/pgvector/pgvector))
   against PostgreSQL 16 with Visual Studio Build Tools (MSVC) — cleanest provenance: you compile
   the exact upstream tarball yourself and can record the commit hash in your documentation.
   Moderate effort (~30 minutes).
2. **A vetted prebuilt Windows binary** from a trusted internal source — only if your organization
   has one it can attest to; verify checksums before use. Community builds of unknown origin are
   not acceptable for evidence work.

> ⚠️ Availability of ready-made Windows binaries changes over time and could not be re-verified at
> the moment this section was written — check the pgvector project's releases/docs on a connected
> machine first. The launcher fails with a clear error if `pg\` is missing or lacks the extension,
> so nothing half-configured can start silently.

### 8.5 Starting and stopping (on the target machine)

- **Start:** double-click `start-sentinel-cpu.bat` (or your GPU variant). The first run initializes
  the database (~1 minute); later starts are fast. When ready, a browser opens at
  `http://localhost:8080`. Re-running while it is already up just re-opens the browser.
- **Stop:** double-click `stop-sentinel.bat` — stops API + embedder + PostgreSQL; all data stays.
- **Logs** (if something goes wrong): `logs\api.log`, `logs\embedder-<variant>.log`,
  `logs\postgres.log`. Quick health check in a terminal: `curl -s localhost:8080/healthz` — expect
  `{"db":"up","embedder":"up","status":"ok"}`; on GPU machines additionally
  `curl -s localhost:8001/healthz` should report `"device":"cuda"`.

Common problems: port 5432 / 8001 / 8080 already used by another program (the launcher tells you
which one); wrong GPU launcher for your card (it detects the compute capability and says which bat
to use instead); missing `vector` extension (§8.4).

The web application itself works exactly as in chapters 4–5 — same UI, same REST API, same data
model; only how the processes are started differs.
