# Spuštění Sentinelu — uživatelská příručka (česky)

Krok za krokem, jak spustit Sentinel na vlastním počítači a používat ho ze svých skriptů.
Příručka je psaná tak, abyste **nebyli programátor** — každý příkaz lze zkopírovat a vložit,
a po každém kroku je napsáno, co byste měli vidět.

- [Co získáte](#co-získáte)
- [1. Před začátkem](#1-před-začátkem)
- [2. Instalace Dockeru (podle platformy)](#2-instalace-dockeru-podle-platformy)
  - [macOS](#macos) · [Linux](#linux) · [Windows (WSL2 + Docker nebo Podman)](#windows-wsl2--docker-nebo-podman)
- [3. Spuštění aplikace](#3-spuštění-aplikace)
- [4. Práce s webovou aplikací](#4-práce-s-webovou-aplikací)
- [5. REST API pro vaše vlastní skripty](#5-rest-api-pro-vaše-vlastní-skripty)
- [6. Aktualizace, zastavení a bezpečnost dat](#6-aktualizace-zastavení-a-bezpečnost-dat)
- [7. Řešení problémů](#7-řešení-problémů)
- [8. Nativní nasazení pro Windows (bez Dockeru / WSL2)](#8-nativni-nasazeni-pro-windows-bez-dockeru--wsl2)

---

## Co získáte

Sentinel je nástroj pro **vyhledávání obrázků podle textu i podle ukázkového obrázku**:
do případů indexujete fotografie a pak je najdete zadáním popisu („červený sedan, vjezd do
přístavu") nebo nahráním ukázkové fotky. Celé běží na vašem počítači (nebo na jednom
vnitřním serveru) — bez cloudu a bez internetu při provozu.

Po provedení kroků níže budete mít:

- **webovou aplikaci** v prohlížeči na adrese `http://localhost:8080` (uživatelské rozhraní), a
- **REST API** na téže adrese, které můžete volat ze svých skriptů (`curl`, Python, …).

Vše běží ve malých izolovaných programech zvaných **kontejnery**, které řídí jeden nástroj:
**Docker**. Závislosti aplikace si nikdy neinstalujete sami — to za vás udělá Docker.

---

## 1. Před začátkem

Potřebujete tři věci:

| # | Co | Jak zkontrolovat / získat |
|---|----|---------------------------|
| 1 | Počítač s alespoň **8 GB RAM** a ~5 GB volného místa na disku (váhy modelu jsou ~0,6 GB, Docker obrazy několik GB) | — |
| 2 | **Složku repozitáře Sentinelu** na vašem počítači (např. `~/sentinel` nebo `C:\Users\you\sentinel`) | Uvnitř by měla být soubory jako `docker-compose.yml`, `README.md` a složka `weights/` |
| 3 | Nainstalovaný **Docker** (další kapitola) | V terminálu: `docker compose version` musí vypsat číslo verze |

> **Windowsový stroj bez Dockeru / WSL2?** Přeskočte kapitoly 2–3 a jděte rovnou do
> [kapitoly 8](#8-nativni-nasazeni-pro-windows-bez-dockeru--wsl2) — nativní balíček běží vše z jedné
> složky, bez kontejnerů i virtualizace.

> ⚠️ **Důležité — váhy modelu.** Soubor `weights/open_clip_model.safetensors`
> (~605 MB) **není součástí git repozitáře** (je příliš velký). Před prvním spuštěním ho musíte
> zkopírovat do složky `weights/`. Pokud chybí, aplikace se sice spustí, ale zobrazí chybu typu
> `no open_clip checkpoint found`. Soubor si vyžádejte od správce projektu.

---

## 2. Instalace Dockeru (podle platformy)

Vyberte **jednu** sekci podle vašeho operačního systému. Na konci ověřte:

```bash
docker compose version
```

Měli byste vidět něco jako `Docker Compose version v2.x.y`. Pokud příkaz není nalezen,
nejprve zavřete a znovu otevřete terminál; pokud to stále nefunguje, projděte si kroky pro vaši platformu.

### macOS

1. Nainstalujte Docker Desktop — buď v Terminálu:
   ```bash
   brew install --cask docker        # vyžaduje Homebrew (https://brew.sh)
   ```
   nebo stáhněte `.dmg` z <https://www.docker.com/products/docker-desktop/> a přetáhněte
   Docker do složky Applications.
2. Spusťte **Docker Desktop** ze složky Applications. Při prvním spuštění se zeptá na povolení
   instalace virtuálního stroje — povolte (je to normální; kontejnery potřebují uvnitř macOSu
   malé linuxové prostředí).
3. Počkejte, ikona velryby v liště přestane animovat a zobrazí se
   **„Docker Desktop is running"**.
4. Ověřte: otevřete Terminál (`Cmd+Space` → napište `terminal`) a spusťte `docker compose version`.

> Alternativy: **OrbStack** nebo **Colima** jsou lehčí Docker enginy pro macOS, které s tímto
> projektem také fungují; kroky níže ale předpokládají Docker Desktop, protože je nejběžnější.

### Linux

1. Nainstalujte Docker Engine (funguje na Ubuntu/Debianu a většině dalších distribucí):
   ```bash
   curl -fsSL https://get.docker.com | sh
   ```
2. Povolte si spouštět Docker bez `sudo` při každém příkazu:
   ```bash
   sudo usermod -aG docker $USER
   ```
3. **Odhlás'te se a znovu přihlaste** (nebo restartujte počítač), aby nová skupina platila.
4. Ověřte:
   ```bash
   docker compose version
   ```

> **Místo Dockeru Podman?** Podman je náhrada, která běží bez démona. Nainstalujte ho z balíčků
> vaší distribuce (`sudo apt install podman`) a navíc most pro compose `pipx install podman-compose`.
> Poté ve všech příkazech této příručky nahraďte `docker compose …` za `podman compose …`.
> Základní trojslužbová sada funguje; volitelný GPU override soubor podman-compose nepodporuje.

### Windows (WSL2 + Docker nebo Podman)

Windows neumí spouštět linuxové kontejnery přímo — potřebuje malý linuxový systém zvaný
**WSL2** (Windows Subsystem for Linux). Nejprve nainstalujte WSL2, a na něj pak Docker.

#### Krok A — instalace nebo aktualizace WSL2

Otevřete **PowerShell jako správce** (pravým tlačítkem na tlačítko Start → „Terminal (Administrátor)"
nebo „Windows PowerShell (Administrátor)") a spusťte:

```powershell
wsl --install
```

- Nainstaluje WSL2 s Ubuntu výchozí. Pokud už WSL2 máte, tento příkaz ho aktualizuje.
- **Restartujte počítač**, jak se vás požádá. Po restartu se otevře modré okno a požádá o vytvoření
  uživatelského jména a hesla pro Ubuntu — proveďte to (je to přihlášení do Linuxu, oddělené od Windows).

Zkontrolujte, jakou verzi máte:

```powershell
wsl --version
```

Pokud hlásí, že je WSL2 zastaralé, nebo selhává s chybami, aktualizujte engine:

```powershell
wsl --update
```

> **Problémy s WSL:** pokud `wsl --install` hlásí problém s virtualizací, zapněte ji v nastavení
> BIOSu/UEFI počítače (hledejte „Intel VT-x" nebo „AMD-V"). Zda je zapnutá, zjistíte v Správci
> úloh → Výkon → CPU → dole vpravo: „Virtualizace: Zapnuto".

#### Krok B — instalace Docker Desktop (doporučeno)

1. Stáhněte instalační program z <https://www.docker.com/products/docker-desktop/> a spusťte ho.
2. V **Nastavení → Obecné** v Docker Desktop ujistěte se, že je zaškrtnuto **„Use the WSL 2 based engine"**.
3. Spusťte Docker Desktop a počkejte na „Docker Desktop is running".
4. Ověřte v PowerShellu:
   ```powershell
   docker compose version
   ```

> 💡 **Tip pro výkon (důležité ve Windows):** složku Sentinelu nechte **uvnitř domovské složky WSL2**,
> ne na windowsovém disku. Soubory na `C:\` kontejnery čtou výrazně pomaleji a aplikace při každém
> spuštění čte soubor váh o velikosti 0,6 GB. Přesun: v okně Ubuntu spusťte
> `cp -r /mnt/c/Users/you/sentinel ~/sentinel` a pak vždy pracujte z `~/sentinel`.

#### Krok C — alternativa: Podman ve Windows

Pokud preferujete Podman před Docker Desktopem:

1. V okně Ubuntu nainstalujte Podman a most pro compose:
   ```bash
   sudo apt update && sudo apt install -y podman
   pipx install podman-compose        # nebo: sudo apt install -y python3-pip && pip3 install --user podman-compose
   ```
2. Ověřte v Ubuntu (ne v PowerShellu): `podman compose version`.
3. Všude níže používejte `podman compose …` místo `docker compose …`.

---

## 3. Spuštění aplikace

Všechny příkazy této kapitoly se spouštějí **uvnitř složky Sentinelu**. Otevřete terminál své
platformy a nejdříve do ní přejděte:

| Platforma | Příkaz, kam jít |
|-----------|-----------------|
| macOS / Linux | `cd ~/sentinel` (nebo tam, kde máte složku) |
| Windows + Docker Desktop | PowerShell: `cd C:\Users\you\sentinel` — nebo pokud jste dodrželi tip výše, použijte okno Ubuntu a `cd ~/sentinel` |

**Krok 1 — vytvořte konfigurační soubor.** Aplikace potřebuje heslo pro svou vnitřní databázi.
Zkopírujte ukázkovou konfiguraci a změňte heslo na silné:

```bash
cp .env.example .env
```

Pak otevřete `.env` v libovolném textovém editoru (ve Windows: pravým tlačítkem → Otevřit pomocí → Poznámkový blok)
a nastavte:

```
POSTGRES_PASSWORD=<your-password>
```

> ⚠️ Udělejte to **před prvním spuštěním**. Pozdější změna vyžaduje smazání všech dat.

**Krok 2 — sestavte a spusťte.** Při úplně prvním běhu stáhne několik obrazů a sestaví aplikaci
(5–15 minut podle připojení; podruhé to trvá sekundy):

```bash
docker compose up -d --build
```

Měli byste vidět řádky končící `Started` pro tři služby: `db`, `embedder`, `api`.

**Krok 3 — zkontrolujte, že vše žije.** Ve *druhém* okně terminálu (nebo ve stejném po stisku Enter):

```bash
curl http://localhost:8080/healthz
```

Očekávaná odpověď:

```json
{"status":"ok","embedder":"up","db":"up"}
```

> Ve **Windows PowerShellu** se obyčejné `curl` chová jinak — použijte `curl.exe`, nebo tento krok
> vynechte a rovnou otevřete prohlížeč (další krok). Pokud aplikace běží, stránka se načte.

**Krok 4 — otevřete aplikaci.** V prohlížeči přejděte na:

```
http://localhost:8080
```

Uvidíte přihlašovací obrazovku se dvěmi záložkami: **Přihlásit se** a **Vytvořit účet**.

- Při čisté instalaci použijte **Vytvořit účet**: zadejte libovolné **6ciferné policejní osobní číslo**,
  své jméno a heslo alespoň 8 znaků. První účet se stane **administrátorem** (může vytvářet účty
  pro ostatní policisty). Pozdější registrace jsou obyčejné účty.
- Přihlaste se tímto účtem. Hotovo — vítejte v Sentinelu!

> Ostatní lidé ve vaší lokální síti mohou používat stejnou instalaci otevřením
> `http://<ip-adresa-váš-počítač>:8080` ve svém prohlížeči (IP zjistíte příkazem `ipconfig` ve Windows,
> `ip addr` v Linuxu/macOS). Registrace je záměrně otevřená — nástroj je určen pouze pro důvěryhodné
> vnitřní sítě.

---

## 4. Práce s webovou aplikací

Rychlá ukázka toho, co po přihlášení umíte:

1. **Vytvoření případu** — tlačítko vlevo nahoře („Nový případ"). Případ je soukromá složka
   důkazních fotek; nikdo jiný ji nevidí, dokud ji nesdílíte.
2. **Přidání obrázků** — otevřete záložku *Indexace* a přetáhněte fotografie (nebo celou složku)
   do oblasti pro přetažení, nebo použijte „Vybrat soubory". Podporováno: JPG, PNG, WEBP, BMP, TIFF,
   až 64 MiB na soubor. Uvidíte jediný ukazatel průběhu se počty („Indexuji… 12 / 34") — bez seznamu
   souborů, takže i složky s tisíci fotek zůstávají rychlé. Neúspěšné soubory jsou uvedeny pod ukazatelem (název + důvod).
3. **Vyhledávání** — otevřete záložku *Hledat*:
   - napište textový dotaz (např. „červený sedan") nebo nahrajte ukázkovou fotku a stiskněte Hledat;
   - výsledky zobrazují skóre podobnosti od −1 do 1 (vyšší = podobnější); u tohoto modelu skutečné
     shody typicky dosahují **0,2–0,4** a úplně stejný obrázek ~1,0;
   - posuvníkem **hranice skóre** schováte slabé zásahy a *Top N / Bottom N* proberete jen nejsilnější
     nebo nejslabší výsledky (užitečné pro kontrolu falešných pozitiv); v režimu *Bottom N* při
     zvyšování hranice kladným směrem zahodíte slabé výsledky a zobrazíte další nejslabší zásahy,
     které pořád vyhovují;
   - zaškrtněte jednotlivé výsledky a stiskněte **Stáhnout vybrané**, nebo si nechte stáhnout vše nad
     hranicí jako ZIP.
4. **Sdílení případu** — otevřete menu případu → *Přístup*. Udělte jinému osobnímu číslu (nebo celému
   skupině) roli *editor* (může nahrávat) nebo *viewer* (může hledat a stahovat). Přístup kdykoli zrušíte.
5. **Správa policistů (pouze administrátor)** — záložka *Policisté* umožňuje vytvářet účty pro ostatní
   bez jejich vlastní registrace.
6. **API tokeny** — viz [kapitola 5](#5-rest-api-pro-vaše-vlastní-skripty); vytvářejí se v této záložce.
7. **Pohodlí** — nahoře vpravo: rozbalovací seznam jazyků (36 evropských jazyků) a přepínač světlého/tmavého
   režimu. Obojí se pamatuje pro každý prohlížeč zvlášť.

---

## 5. REST API pro vaše vlastní skripty

Stejný server, který servíruje webové rozhraní, umí i obyčejné HTTP/JSON API na `http://localhost:8080`
(nebo `http://<ip-serveru>:8080`). Kompletní smlouva se všemi koncovými body a chybovými kódy: [`docs/API.md`](API.md).
Tato kapitola je praktická část pro skriptování.

### 5.1 Autentizace — používejte bearer token (doporučeno)

Existují dva způsoby; **skripty by vždy měly používat API token**:

| | Relace prohlížeče | Bearer token |
|---|-------------------|--------------|
| Jak ho získáte | přihlášením přes rozhraní | vytvoříte v rozhraní: nahoře vpravo → **API tokens** → *Create* (dejte mu jméno, např. `my-script`) |
| Co posíláte | cookie + CSRF hlavičku u každé změny | jednu hlavičku: `Authorization: Bearer <token>` |
| Vhodné pro | lidi v prohlížeči | skripty, pipeline, cron úlohy |

Token se zobrazí **přesně jednou** při vytvoření — okamžitě si ho zkopírujte do skriptu nebo správce
hesel. Platí, dokud ho nezrušíte v rozhraní; zacházejte s ním jako s heslem.

### 5.2 Koncové body, které budete skutečně používat

Základní adresa níže: `http://localhost:8080`. Každý příklad posílá hlavičku tokenu — nahraďte
`YOUR_TOKEN` svým skutečným tokenem.

| Co | Požadavek |
|----|-----------|
| Zdraví (bez autentizace) | `GET /healthz` |
| Seznam mých případů | `GET /api/v1/cases` |
| Vytvořit případ | `POST /api/v1/cases` tělo `{"name":"Můj případ"}` |
| Smazat případ (pouze vlastník) | `DELETE /api/v1/cases/<id-případu>` — smaže obrázky, soubory i vektory |
| Seznam indexovaných obrázků případu | `GET /api/v1/cases/<id-případu>/images` |
| Indexovat jeden obrázek | `POST /api/v1/cases/<id-případu>/index` (multipart: `file`, volitelně `caption`) |
| Odebrat jeden obrázek | `DELETE /api/v1/cases/<id-případu>/images/<id-obrázku>` |
| Textové hledání v případu | `GET /api/v1/cases/<id-případu>/search/text?q=red%20sedan&k=5` |
| Hledání podle obrázku v případu | `POST /api/v1/cases/<id-případu>/search/image` (multipart: `file`, volitelně `k`) |
| Stáhnout obrázky jako ZIP | `POST /api/v1/cases/<id-případu>/download` tělo `{"image_ids":["…","…"]}` (max 5000) |

Výsledky hledání vypadají takto — skóre je kosinusová podobnost, seřazeno od nejlepšího:

```json
{"query":"red sedan","results":[{"id":"a9bf886f-…","score":0.267,"caption":""}]}
```

### 5.3 Příklady k zkopírování (curl)

Vytvořte případ a zapamatujte si jeho id:

```bash
TOKEN="***"
BASE="http://localhost:8080"

CASE_ID=$(curl -s "$BASE/api/v1/cases" -H "Authorization: Bearer $TOKEN" \
  | python3 -c 'import json,sys; print(json.load(sys.stdin)[0]["id"])')   # nebo vytvořte nový:
# curl -s -X POST "$BASE/api/v1/cases" -H "Authorization: Bearer $TOKEN" \
#      -H "Content-Type: application/json" -d '{"name":"Script case"}'
```

Indexujte fotografii (s volitelným popisem):

```bash
curl -s -X POST "$BASE/api/v1/cases/$CASE_ID/index" \
  -H "Authorization: Bearer $TOKEN" \
  -F "file=@/cesta/k/photo.jpg" -F "caption=red sedan at harbor"
# → {"id":"…","filename":"….jpg","caption":"red sedan at harbor"}
```

Textové hledání (top 5):

```bash
curl -s "$BASE/api/v1/cases/$CASE_ID/search/text?q=red%20sedan&k=5" \
  -H "Authorization: Bearer $TOKEN"
```

Hledání podle ukázkové fotky:

```bash
curl -s -X POST "$BASE/api/v1/cases/$CASE_ID/search/image" \
  -H "Authorization: Bearer $TOKEN" \
  -F "file=@/cesta/k/ukazka.jpg" -F "k=5"
```

Stáhněte nejlepší výsledky jako ZIP (nahraďte id):

```bash
curl -s -X POST "$BASE/api/v1/cases/$CASE_ID/download" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"image_ids":["a9bf886f-…","911e9a05-…"]}' -o results.zip
```

### 5.4 Kompletní příklad v Pythonu

Uložte jako `sentinel_client.py` (potřebuje jen standardní knihovnu + `requests`: `pip install requests`):

```python
import requests

BASE = "http://localhost:8080"          # nebo http://<ip-serveru>:8080 u sdíleného serveru
TOKEN = "***"                          # z rozhraní → API tokens
H = {"Authorization": f"Bearer {TOKEN}"}

# 1) vytvořit případ (nebo použít existující id z GET /api/v1/cases)
case = requests.post(f"{BASE}/api/v1/cases", headers=H, json={"name": "Script case"}).json()["case"]
case_id = case["id"]
print("případ:", case_id)

# 2) indexovat lokální fotografii
with open("/cesta/k/photo.jpg", "rb") as f:
    r = requests.post(f"{BASE}/api/v1/cases/{case_id}/index", headers=H,
                      files={"file": ("photo.jpg", f)}, data={"caption": "red sedan"})
print("indexováno:", r.json()["id"])

# 3) textové hledání — vypiš nejlepší zásahy se skóre
r = requests.get(f"{BASE}/api/v1/cases/{case_id}/search/text",
                 headers=H, params={"q": "red sedan", "k": 5})
for hit in r.json()["results"]:
    print(round(hit["score"], 3), hit["id"], hit["caption"])

# 4) stáhnout nejlepší zásahy jako ZIP
best = [r2["id"] for r2 in requests.get(
    f"{BASE}/api/v1/cases/{case_id}/search/text", headers=H, params={"q": "red sedan", "k": 3}).json()["results"]]
with open("top3.zip", "wb") as out:
    out.write(requests.post(f"{BASE}/api/v1/cases/{case_id}/download",
                            headers=H, json={"image_ids": best}).content)
```

### 5.5 Chování, které musí váš skript zvládnout

- **503 + hlavička `Retry-After`** — server je zaneprázdněn (mnoho souběžných požadavků). Počkejte
  uvedený počet sekund a zkuste to znovu; nesnažte se ho přebít.
- **429 + `Retry-After: 60`** — příliš mnoho neúspěšných přihlášení/registrací za 15 minut (tyče
  pouze login/register, ne volání s tokenem).
- **Skóre je kosinusová podobnost v rozmezí [−1, 1].** U tohoto modelu skutečné shody typicky
  dosahují ~0,2–0,4 a identický obrázek ~1,0 — hranice kolem 0,15–0,2 je rozumný výchozí bod pro
  „je to opravdu shoda?". Doladte si ji na vlastním materiálu.
- **Izolace případů** — výsledky hledání nikdy nepřesahují hranice případu; id z jiného případu v
  požadavku na stažení se ticho zahodí.
- Nahrávání je omezeno na **64 MiB na obrázek**; ZIP export na **5000 obrázků**.

---

## 6. Aktualizace, zastavení a bezpečnost dat

**Aktualizace na nejnovější verzi:**

```bash
git pull                       # stáhněte nový kód
docker compose up -d --build   # přestavte + restartujte; trvá minutu dvě
```

Vaše případy, účty a nastavení přežijí — žijí v Docker **svazcích** (volumes), ne ve složce.

**Zastavení (data zůstávají):**

```bash
docker compose down            # kontejnery se zastaví; příští `up` spustí vše znovu se všemi daty
```

**Znovu spuštění později:** stačí znovu spustit `docker compose up -d --build`.

> ⚠️ **`docker compose down -v` smaže VŠECHNA data** — každý účet, případ, obrázek i vektor.
> Používejte jen pro úplné resetnutí instalace (pak budete potřebovat nové heslo v `.env`).

Kde jsou moje data? V Docker svazcích (`sentinel-data` pro soubory, `pg-data` pro databázi),
které spravuje sám Docker. Zálohujte je takto:

```bash
docker run --rm -v sentinel-clip_api_sentinel-data:/d -v "$PWD":/backup alpine tar czf /backup/sentinel-files.tar.gz -C /d .
docker run --rm -v sentinel-clip_api_pg-data:/var/lib/postgresql/data -e POSTGRES_PASSWORD=<password-from-.env> pgvector/pgvector:pg16 pg_dumpall -U sentinel > backup-db.sql
```

(Na přizpůsobte názvy svazků, pokud se liší — vypíšete je příkazem `docker volume ls | grep sentinel`.)

---

## 7. Řešení problémů

| Příznak | Co dělat |
|---------|----------|
| Při spuštění `port is already allocated` | Port 8080 (nebo 5432/8001) obsazuje něco jiného. Zastavte to, nebo změňte publikované porty v `docker-compose.yml`. |
| Health check dlouho hlásí `"embedder":"down"` | Model se při prvním spuštění načítá (~30–60 s). Počkejte a zkontrolujte znovu. Pokud to trvá: `docker compose logs -f embedder` — hledejte `no open_clip checkpoint found` → chybí soubor váh (viz kapitola 1). |
| Přihlášení selhá se 429 | Více než 5 neúspěšných pokusů za 15 minut. Počkejte minutu (`Retry-After`) a zkuste to znovu, nebo požádejte administrátora o vytvoření účtu v záložce Policisté. |
| Windows: v PowerShellu není příkaz `docker` | Docker Desktop neběží (spusťte ho), nebo jste nainstalovali WSL2, ale ne Docker — zopakujte krok B kapitoly 2. |
| Windows: chyby WSL / „not enabled" | Spusťte jako správce `wsl --update`, restartujte; zkontrolujte, že je virtualizace zapnutá (Správce úloh → Výkon → CPU). |
| Windows: velmi pomalé první načtení aplikace | Složka projektu pravděpodobně leží na windowsovém disku (`C:\…`). Přesuňte ji do domovské složky WSL2 (`~/sentinel`) — viz tip v kapitole 2. |
| Změnil jsem `POSTGRES_PASSWORD`, ale nic se neděje / přihlášení do DB selhává | Heslo se čte jen při vytvoření svazku databáze (první spuštění). Pozdější změna vyžaduje úplné resetnutí: `docker compose down -v` + nový `.env` (**smaže všechna data**). |
| Chci vidět, co služby dělají | `docker compose logs -f api` nebo `docker compose logs -f embedder` (Ctrl+C pro ukončení sledování). |
| Uživatel Podmanu: GPU override nefunguje | Očekává se — `podman-compose` nepodporuje rezervaci NVIDIA zařízení. CPU sada je plně podporovaná; pro GPU použijte na tom stroji Docker. |

**Volitelně — akcelerace GPU.** Pokud váš server má grafickou kartu NVIDIA, dva compose přepisy vymění
embedder za CUDA build: `docker-compose.gpu-old.yml` (CUDA 12.6) pro karty Maxwell/Pascal/Volta a
`docker-compose.gpu-new.yml` (CUDA 13.0) pro karty Turing a novější — řada ovladačů R580 pokrývá obě
generace. Kompletní matici, podmínky hostitele a ověření (po spuštění by mělo `curl localhost:8001/healthz`
hlásit `"device":"cuda"`) najdete v [`docs/ARCHITECTURE.md` §10](ARCHITECTURE.md).

---

## 8. Nativní nasazení pro Windows (bez Dockeru / WSL2)

> **Stav: nová cesta — zatím neověřena na skutečném windowsovém stroji.** Skripty níže jsou napsané
> a prozkoumané, ale celý průběh (nastavení → první spuštění → vyhledávání) je třeba jednou projít na
> reálném počítači s Windows 10/11, než se na něj budete spolehat. Pokud by něco selhalo, shromážděte
> soubory ze složky `logs\` a přiložte je k hlášení spolu s tím, co jste viděli.

Tuto cestu použijte, když váš stroj **nemůže** běžit Docker Desktop / WSL2 (např. uzamčené forenzní
stanice). Vše běží jako obyčejné windowsové programy z jediné složky — bez kontejnerů, bez
virtualizace a při provozu bez práv správce.

### 8.1 Který spouštěč potřebuji?

| Vaše hardwarové vybavení | Spouštěč | Co používá |
|---|---|---|
| Žádná grafická karta NVIDIA (pouze AMD/Intel) | `start-sentinel-cpu.bat` | inference na CPU |
| NVIDIA Maxwell / Pascal / Volta — compute capability 5,0–7,4 (např. GTX 10xx) | `start-sentinel-gpu-old.bat` | CUDA 12.6 wheels |
| NVIDIA Turing a novější — 7,5+ (RTX 20xx a výše, až po Blackwell) | `start-sentinel-gpu-new.bat` | CUDA 13.0 wheels |

Kartu zkontrolujete v: Správce úloh → **Výkon → GPU**, nebo příkazem `nvidia-smi` v terminálu
(sloupec „compute capability"). Pro obě generace GPU nainstalujte ovladač NVIDIA z řady **R580** —
je to poslední řada, která podporuje i karty starší než Turing a zároveň běží CUDA 13.0, takže jeden
ovladač slouží oběma spouštěčům.

### 8.2 Složka balíčku

Vše leží v JEDNÉ složce (např. `C:\Sentinel`):

| Položka | Co to je | Odkud pochází |
|---|---|---|
| `sentinel-api.exe` | Go API + webové UI na portu 8080 | sestaveno pro Windows (`dist/windows/`) |
| `weights\` | kontrolní bod modelu OpenCLIP (~605 MB) | stejný soubor jako v kapitole 1 — od správce projektu |
| `python_service\` | zdroj embeddru (FastAPI, port 8001) | složka repozitáře |
| `envs\<variant>\` | vestavěný Python + torch wheels pro vaši variantu | sestaveno skriptem `setup-windows-env.bat` (jednorázově, vyžaduje internet) |
| `pg\bin`, `pg\share` | přenosné PostgreSQL 16 **s rozšířením vector** | viz §8.4 — jediná netriviální část |
| `start-sentinel-*.bat`, `stop-sentinel.bat`, `sentinel-native-start.bat` | spouštěče | složka repozitáře |

Během provozu se objeví další dvě složky: `data\` (vaše obrázky) a `pg\data\` (databáze), kromě toho
`logs\`. **Pro zálohu dat zálohujte právě tyto tři.**

### 8.3 Jednorázové nastavení (na stroji S PŘÍSTUPEM K INTERNETU)

1. Zkopírujte složku repozitáře a `sentinel-api.exe` do `C:\Sentinel`.
2. Otevřete terminál v `C:\Sentinel` a spusťte:
   ```bat
   setup-windows-env.bat cpu        :: nebo: gpu-old / gpu-new — viz 8.1
   ```
   Stáhne Python 3.11 a odpovídající torch wheels (několik GB) do `envs\<variant>\`. Na konci vypíše
   ověřovací řádek s verzí torch.
3. Získejte `pg\` — viz §8.4.

Poté zkopírujte celou složku `C:\Sentinel` na cílový (odpojený) stroj. Další internet už nikdy při
provozu není potřeba.

### 8.4 Získání PostgreSQL 16 + pgvector pro Windows (`pg\`)

Dockerová cesta to dostává zadarmo z obrazu `pgvector/pgvector:pg16`; nativně musíte do
`C:\Sentinel\pg\` umístit instalaci PostgreSQL 16 **s nainstalovaným rozšířením vector**, aby tam
byly `pg\bin\initdb.exe`, `pg_ctl.exe`, … a `pg\share\extension\vector*`.

Možnosti, seřazené podle preference pro forenzní prostředí:

1. **Sestavení pgvector z oficiálního zdroje** ([github.com/pgvector/pgvector](https://github.com/pgvector/pgvector))
   proti PostgreSQL 16 pomocí Visual Studio Build Tools (MSVC) — nejčistší provenience: sami
   zkompilujete přesný upstream tarball a můžete do dokumentace zaznamenat hash commitu. Střední
   náročnost (~30 minut).
2. **Ověřený předkompilovaný windowsový binář** z důvěryhodného vnitřního zdroje — pouze pokud ho
   vaše organizace dokáže garantovat; před použitím ověřte checksumy. Komunitní buildy neznámého
   původu pro práci s důkazy nejsou přijatelné.

> ⚠️ Dostupnost hotových windowsových binářů se v čase mění a v době psaní této kapitoly ji nebylo
> možné znovu ověřit — na připojeném stroji nejdřív zkontrolujte releases/dokumentaci projektu
> pgvector. Spouštěč selže s jasnou chybou, pokud `pg\` chybí nebo nemá rozšíření, takže nic
> polonastaveného se nenastartuje ticho.

### 8.5 Spuštění a zastavení (na cílovém stroji)

- **Spuštění:** dvojklik na `start-sentinel-cpu.bat` (nebo vaši GPU variantu). První spuštění
  inicializuje databázi (~1 minuta); pozdější starty jsou rychlé. Jakmile je vše hotovo, otevře se
  prohlížeč na adrese `http://localhost:8080`. Opětovné spuštění při běžící aplikaci jen znovu
  otevře prohlížeč.
- **Zastavení:** dvojklik na `stop-sentinel.bat` — zastaví API + embedder + PostgreSQL; všechna data
  zůstanou.
- **Logy** (pokud by něco selhalo): `logs\api.log`, `logs\embedder-<variant>.log`,
  `logs\postgres.log`. Rychlá kontrola v terminálu: `curl -s localhost:8080/healthz` — očekávejte
  `{"db":"up","embedder":"up","status":"ok"}`; na strojích s GPU navíc by mělo
  `curl -s localhost:8001/healthz` hlásit `"device":"cuda"`.

Časté problémy: porty 5432 / 8001 / 8080 obsazuje jiný program (spouštěč řekne, který); špatná GPU
varianta pro vaši kartu (detekuje compute capability a řekne, který bat použít místo ní); chybějící
rozšíření vector (§8.4).

Webová aplikace sama funguje přesně jako v kapitolách 4–5 — stejné UI, stejné REST API, stejný
datový model; liší se jen způsob, jakým se procesy spouštějí.
