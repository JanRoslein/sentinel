# Sentinel — multimodální vyhledávání obrámků (OpenCLIP ViT-B/32 + pgvector)

Interní nástroj pro důvěryhodné policejní sítě: policisté se mohou registrovat sami,
vytvářet případy, indexovat obrázky s popisy a vyhledávat podle textu nebo příkladu obrázku.
Výsledky nikdy nepřicházejí přes hranice případů; přístup v rámci případu se řídí ACL
(vlastník > editor > přehledatel) a sdílení prostřednictvím skupin ovládá přístup. Hromadné
indexování reportuje pouze souhrn průběhu — kolik obrámků se načetlo, kolik selhalo a živý
pruh průbědu vložování (embeddingů) na serveru — nikdy nikoli seznam podle jednotlivých
souborů.

Stack: Go/Gin API (:8080) poskytující vložený jednostránkový frontend (všechny assety jsou
lokální, bez CDN), Python FastAPI služba pro vložení (:8001) zajišťující vyhledávání v rámci
případu na pgvector a PostgreSQL — s pgvector rozšířením — jako systém záznamu pro
uživatele/relace/případy/ACLs **a zároveň** vectorové úložiště. Celý kontrakt viz `docs/API.md`,
design a naměřená výkonost viz `docs/ARCHITECTURE.md`.

## Zamýšlené použití, přesnost a odpovědné používání

Sentinel je určen zejména pro **ověřené policejní vyšetřování, řazení a přezkum důkazů a další
autorizované workflow kontroly dokumentů a obrázků**. Hlavním účelem je pomoci rychle zúžit velké
sbírky obrázků na kandidátní položky pro **ruční kontrolu**: například najít možné zásahy podle
textového popisu nebo příkladového obrázku, upřednostnit, které autorizované obrázky má člověk
prověřit jako první, zkontrolovat falešné pozitiva, nebo najít potenciálně relevantní materiál před
podrobnějším zkoumáním.

**Bottom N slouží ke kontrole výsledků s nejnižšími shodnými skóre; Top N ke kontrole nejsilnějších
kandidátů; hranice skóre může odstranit slabé výsledky. Ani jedno z toho výsledek nedělá definitivním.**
Jde o filtr kandidátů, nikoli certifikovaný klasifikátor obrázků zaměřený na přesnost (například
Vision Transformer nebo CNN), nikoli právní závěr a nikoli důkaz, že obrázek něco obsahuje nebo
neobsahuje.

Přesnost se liší. Výsledky jsou přibližné sémantické vyhledávání s **falešně pozitivními i falešně
negativními výsledky**; skóre není kalibrovaná pravděpodobnost ani jistota viny, protiprávnosti,
věku, identity nebo obsahu. Kvalita závisí na dotazu, obrázku, datové sadě, jazyce, znění promptu,
hranici skóre, modelu a doméně. Zabalený checkpoint OpenCLIP ViT-B/32 byl trénován na nekurátovaných
datech z webu; upstream model card uvádí trénování i hodnocení pouze pro angličtinu a označuje
neprověřené nebo neomezené nasazení, sledování (surveillance) a rozpoznávání obličejů jako
out-of-scope. Pro konkrétní úkol ověřte recall a precision na autorizované reprezentativní datové
sadě a zachovejte příslušnou lidskou verifikaci, chain of custody, řízení přístupu, audit a
organizační pravidla. Vyhledávejte pouze materiál, ke kterému máte zákonné oprávnění; oprávnění ke
sdílení případu není náhradou za zákonnou pravomoc.

### NSFW, CSAM a citlivé důkazy

Model umí pomoci vytvořit **možné relevantní zásahy pro autorizovanou lidskou kontrolu**, ne spolehlivé
závěry. NSFW obsah není nutně CSAM (materiál sexuálního zneužívání dětí); vysoké ani nízké CLIP
skóre nedokazuje přítomnost protiprávního materiálu. Sentinel zejména **není certifikovaný detektor
CSAM**; nedokáže spolehlivě zjistit, zda CSAM je nebo není přítomno, zda osoba je dítě, zda k
zneužití došlo, nebo zda materiál lze legálně vlastnit. Nenahrazuje schválené specializované
screeningové nástroje, posouzení kvalifikovaného experta, povinné hlášení ani jiné právní povinnosti.

Relevantní autorizovaná použití zahrnují řazení datové sady, u které je známo nebo podezřelé, že
obsahuje zakázaný materiál; upřednostnění, které již autorizované položky má kvalifikovaný reviewer
prověřit; hledání možných zásahů pro zadaný dotaz; a kontrolu smíšených sbírek při zachování důkazů.
Nepoužívejte aplikaci k vyhledávání, kopírování, vytváření, šíření ani zpřístupnění CSAM, NSFW nebo
jiného citlivého materiálu bez zákonného oprávnění; omezte přístup; izolujte a bezpečně uložte
podezřelé CSAM; zachovejte požadované důkazy; nedívejte se na něj sami, pokud k tomu nejste vyškoleni,
pověřeni a podle zákona oprávněni; a dodržujte platná pravidla hlášení, uchování, chain of custody,
soukromí a právního řízení. Výsledek, který nebyl nalezen, ani výsledek bez shody neprokazuje, že
datová sada je čistá. Ověřte aktuální zákon a organizační pravidla.

Upstream model card uvádí, že trénovací data nejsou kurátovaná, mohou obsahovat silně nepříjemný
nebo znepokojivý obsah, a nabízí volitelné NSFW filtrování, které neodstraní veškerý škodlivý
obsah. Provenience checkpointu odkazuje na původní anglickou podmnožinu LAION-2B / LAION-5B, nikoli
na záruku, že váhy jsou CSAM-free. Původní release LAION-5B byl stažen pending safety review po
hlášeních o CSAM odkazech; pozdější LAION Re-LAION je očištěná nástupnická datová sada, ale model
card tohoto checkpointu neuvádí trénování na Re-LAION. Licence MIT pro model není povolení zpracovávat
zakázaný obsah a nezaručuje čistotu trénovacích dat, přesnost ani zákonné nakládání. Na vstupní
obrázky, datové sady, výstupy a důkazy se vztahují samostatné právní, privacy, copyright,
chain-of-custody a policy povinnosti. Poraďte se s právními, child-safety a forenzními odborníky;
tento text není právní rada.

## Licence

Vlastní zdrojový kód, dokumentace a projektové assety v tomto repository jsou licencovány pod
**Apache License, Version 2.0**. Viz [LICENSE](LICENSE) (`Apache-2.0`). Tím se nelicencují ani
nenahrazují samostatně licencované komponenty.

Third-party komponenty si zachovávají vlastní licence, copyright notices, model cards, podmínky
datových sad, omezení a attribution requirements. Patří sem MIT-licencovaný OpenCLIP software a
MIT-tagged checkpoint `CLIP-ViT-B-32-laion2B-s34B-b79K` v `weights/`, MIT-licencovaný Bootstrap +
Popper, zabalená písma pod SIL Open Font License 1.1, PostgreSQL/pgvector, Python a Go závislosti,
container bases a komponenty CUDA/PyTorch, pokud se používají. Zachovejte jejich notices a před
redistribucí nebo nasazením ověřte licence + model terms, zejména podmínky checkpointu. Kořenová
licence `Apache-2.0` neslibuje přesnost, bezpečnost, právní compliance, čistotu datových sad ani
CSAM safety. Tento přehled je informativní, nikoli právní rada; před vydáním ověřte přesné verze
komponent a povinnosti.

## Rychlý start (Docker — doporučeno)

```bash
docker compose up -d --build
# → http://localhost:8080  (health: /healthz hlásí api + embedder + db)
```

Není potřeba žádná konfigurace: přístupové údaje databáze ve všech třech službách mají
výchozí hodnotu `sentinel/sentinel`, takže čistý start funguje od začátku — na důvěryhodných
interních sítích. Chcete použít jiná údaje? Zkopírujte `.env.example` jako `.env`, vložte tam
`POSTGRES_PASSWORD` a to **před** první start — PostgreSQL hodnotu aplikuje pouze při
inicializaci prázdného datového adresáře (později ji změnit lze jen po smazání svazce `pg-data`).

UI otevřete a vytvořte účet — registrace je otevřená na této důvěryhodné síti; první účet
se stane administrátorem, pozdější účty jsou obyčejní policisté. Samotný účet žádný přístup
k případu neposkytuje: případy jsou soukromé, dokud nejsou sdíleny prostřednictvím ACL
nebo skupiny.

## GPU deployment (volitelné)

Výchozí stack běží embedder na CPU. Pro GPU inference vyberte si variantu, která odpovídá
výpočetní kapacitě vaší karty (`nvidia-smi`):

| Era karty | Výpočetní kapabilita | Compose soubor | Torch wheels |
|---|---|---|---|
| Maxwell / Pascal / Volta (GTX 9xx–10xx, P40, V100) | sm_50 – sm_70 | `docker-compose.gpu-old.yml` | CUDA 12.6 |
| Turing → Blackwell (RTX 20xx … RTX 50xx) | sm_75 – sm_120 | `docker-compose.gpu-new.yml` | CUDA 13.0 |

To je pevné rozdělení, nikoli jen volba: CUDA 13 odstranila architektury před Turingem, takže
`gpu-new` image nemůže běžet na kartách Maxwell/Pascal/Volta (a PyTorch 2.14.x je poslední
verze, která v CUDA 12.6 wheelách stále obsahuje kernely pro ně). Host requirements: NVIDIA
driver — verze R580 pokrývá obě období, verze R560+ postačí pro gpu-old — plus
[NVIDIA Container Toolkit](https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/latest/install-guide.html).

```bash
# příklad: karta Turing a novější (gpu-*.yml soubory jsou self-contained — stačí jeden soubor)
docker compose -f docker-compose.gpu-new.yml up -d --build
curl -s localhost:8001/healthz    # očekává se "device":"cuda"
```

## Native Windows deployment (bez Docker / WSL2)

Pro stroje, které nemohou běžet Docker Desktop ani WSL2 (např. zamčené forenzní pracovní
stanice), aplikace běží přímo z jediného adresáře — žádné containery, žádná virtualizace
a žádná administrátorská práva při runtime. Tři spustitelné soubory pro dvojitý kliknutí
pokrývají všechny typy hardware:

| Spustitelný soubor | Cílový hardware |
|---|---|
| `start-sentinel-cpu.bat` | Žádná NVIDIA GPU (výpočet na CPU) |
| `start-sentinel-gpu-old.bat` | Maxwell / Pascal / Volta — sm_50–sm_74, CUDA 12.6 wheels |
| `start-sentinel-gpu-new.bat` | Turing a novější — sm_75+, CUDA 13.0 wheels |

Jednorázová konfigurace na připojeném stroji: spusťte `setup-windows-env.bat <varianta>` pro
vytvoření vloženého Python prostředí, poté umístěte portable PostgreSQL 16 **s pgvector** do
`pg\`. Plné návody — včetně získávání Postgres+vector bundle a toho, co dělá každý spustitelný
soubor krok za krokem — viz
[docs/RUNNING.md §8](docs/RUNNING.md#8-native-windows-deployment-no-docker--wsl2)
(čeština: [RUNNING-cs.md §8](docs/RUNNING-cs.md)).

> **Status:** tato cesta je nová, ještě ne ověřená na reálném Windows stroji — viz statusní
> poznámku v RUNNING.md §8.

## Offline deployment (bez internetu na cílovém stroji)

Archivy image se nacházejí v tomto adresáři jako `*.tar.gz` — jeden archiv na obraz,
vytvořený `scripts/build-offline-images.sh` / `.bat` na připojeném stroji. Každá varianta
potřebuje tři z nich:

| Varianta | Archivy k načtení | Compose soubor | Cílový hardware |
|---|---|---|---|
| CPU | `pgvector16.tar.gz`, `sentinel-api-cpu.tar.gz`, `sentinel-embedder-cpu.tar.gz` | `docker-compose.yml` | libovolný host, GPU není potřeba |
| gpu-old (CUDA 12.6) | `pgvector16.tar.gz`, `sentinel-api-cpu.tar.gz`, `sentinel-embedder-gpu-old.tar.gz` | `docker-compose.gpu-old.yml` | Maxwell…Hopper (sm_50–sm_90) |
| gpu-new (CUDA 13.0) | `pgvector16.tar.gz`, `sentinel-api-cpu.tar.gz`, `sentinel-embedder-gpu-new.tar.gz` | `docker-compose.gpu-new.yml` | Turing…Blackwell (sm_75–sm_120) |

### Jednoduchý start (doporučeno)

Zkopírujte tento adresář na offline stroj — compose soubory, `run.sh` / `run.bat` a tři
archivy pro vaši variantu (`images.sha256` taky, pokud požadujete ověřit integritu přenosu
pomocí `sha256sum -c images.sha256`) — a poté spusťte:

```bash
./run.sh              # Linux/WSL — automaticky detekuje CPU vs GPU variantu
./run.sh gpu-old      # nebo přímo zvolte danou variantu
```

```bat
run.bat               :: Windows (Docker Desktop) — stejné chování
run.bat cpu           :: explicitní varianta
```

Skript načte archivy (`docker load`), normalizuje image tagy (`docker tag`), spustí stack
(`docker compose up -d`) a počká na `http://localhost:8080/healthz`. Opakování je bezpečné —
již načtené image jsou přeskočeny a už běžící stack zůstane nezměněný.

### Ruční start (stejné kroky bez skriptu)

```bash
docker load -i pgvector16.tar.gz
docker load -i sentinel-api-cpu.tar.gz
docker load -i sentinel-embedder-cpu.tar.gz     # nebo gpu-old / gpu-new archiv
docker compose up -d                            # CPU; pro GPU použijte -f docker-compose.gpu-{old,new}.yml
curl -s localhost:8080/healthz                  # očekává se {"db":"up","embedder":"up","status":"ok"}
```

GPU hosty stále potřebují NVIDIA driver (větev R580 pokrývá obě epochy) a
[NVIDIA Container Toolkit](https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/latest/install-guide.html)
nainstalované lokálně — to je host software a nelze ho zabalenit. Ověřte GPU inferenci
pomocí `curl -s localhost:8001/healthz` → `"device":"cuda"`.

### Troubleshooting

- **`password authentication failed for user "sentinel"`** — svazec `pg-data` byl inicializován
  s jinými přístupnými údaji než aktuální konfigurace (např. starší `.env`). PostgreSQL hodnotu
  `POSTGRES_PASSWORD` aplikuje pouze při inicializaci *prázdného* datového adresáře, takže
  nesoulad nelze na místě opravit: buď upravte `.env` podle toho, jak byl svazec původně vytvořen,
  nebo smažte a znovu inicializujte — `docker compose down -v` (smaže všechna data) a start znovu.
- **Port už je používán** — předchozí stack nejprve zastavte: `docker compose down`.

## Externí pipeline (bearer tokeny)

Python/CI klienti nepotřebují cookies ani zpracování CSRF: vytvořte token v UI (vpravo
nahoře → **API tokens**), pak pošlete `Authorization: Bearer ***` na jakýkoli endpoint —
ten nese vaši plnou roli, dokud ji neodstraníte. Skopírovaný klient `requests` najdete v UI
na obrazovce Dokumentace a v `docs/API.md`.

## Development run (bez Docker)

Prerequisites: Miniconda v `$HOME/miniconda3` s prostředím `clip_api` (Python 3.11, CPU torch +
`python_service/requirements.txt`) a Go >= 1.24 na PATH. Model weights jsou lokální v
`weights/` — nastavte `MODEL_NAME` tam; nic se nestahuje z HuggingFace.

```bash
# terminal 0 — PostgreSQL s pgvector (oba služby pgvector rozšíření vytvářejí idempotivně
# při startu, takže pořadí startu nezáleží). PGPW je jakékoli heslo; musí se hodit do
# DATABASE_URL v terminálech 1+2 níže.
PGPW=postgres
docker run -d --name sentinel-dev-pg -e POSTGRES_PASSWORD="$PGPW" \
  -p 5432:5432 pgvector/pgvector:pg16

# terminal 1 — embedding služba
MODEL_NAME=$PWD/weights \
DATABASE_URL="postgres://postgres:***@127.0.0.1:5432/postgres?sslmode=disable" \
  $HOME/miniconda3/envs/clip_api/bin/python -m uvicorn app:app --app-dir python_service --port 8001

# terminal 2 — API + frontend
PORT=8080 EMBEDDER_URL=http://127.0.0.1:8001 DATA_DIR=$PWD/data \
  DATABASE_URL="postgres://postgres:***@127.0.0.1:5432/postgres?sslmode=disable" \
  go run .
```

`COOKIE_SECURE=1` označuje session cookie za `Secure` — nastavujte ho jen za TLS; v plain HTTP
interních deployments nechte nechat (výchozí hodnota).

## Testy

```bash
$HOME/miniconda3/envs/clip_api/bin/python -m pytest python_service/tests -q   # app + embedder (PG není potřeba)
scripts/test_db.sh go test ./... -race                                        # Go suite proti throwaway PG
# pgvector testy databázového úložiště potřebují SENTINEL_TEST_DSN — celou
# testovací sadu spustíte přes tentýž helper:
scripts/test_db.sh "$HOME/miniconda3/envs/clip_api/bin/python" -m pytest python_service/tests -q
scripts/e2e.sh                                                                # host E2E (throwaway PG + uvicorn)
docker compose up -d --build && scripts/e2e_docker.sh                         # full-stack E2E
python3 scripts/loadtest.py                                                   # zátěžový test konzistence (P=8: ~6.3 req/s)
```

`scripts/test_db.sh` spouští throwaway PostgreSQL (pgvector image) na :5433, exportuje
`SENTINEL_TEST_DSN`, spustí zadaný příkaz a jej následně zlikviduje — používá se jak pro Go
suite, tak pro testy pgvector úložiště. Soubory image jsou v `data/cases/<case>/images/`;
vektory žijí v tabulce `embeddings` v PostgreSQL.
