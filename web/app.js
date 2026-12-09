// Sentinel SPA — vanilla JS, no framework. All assets are served locally by the Go binary.
'use strict';

const state = {
  user: null,        // {id, name, is_admin}
  csrf: '',          // session CSRF token -> X-CSRF-Token on mutations
  cases: [],         // CaseWithCount[]
  currentCase: null, // case id
  role: '',          // my effective role on the current case
  imageMeta: new Map(), // imageId -> {filename, caption} (from /images)
  results: [],       // last search results [{id, score, caption}] (server-sorted desc)
  cutoff: 0,         // top mode: show scores >= cutoff
  upperBound: -1,    // bottom mode legacy key: inclusion lower bound; show matching scores >= upperBound
  viewMode: 'top',
  selected: new Set(),
  lbIndex: -1,       // lightbox position within visibleResults()
  lastQuery: '',      // last submitted text query — drives full-scan cutoff exports
  lastImageFile: null, // last submitted reference image (File) — drives image-to-image cutoff exports
  caseSet: new Set(), // user-checked cases -> cross-case search/export set (empty = current case)
};

const $ = (sel) => document.querySelector(sel);
const IMAGE_EXT_RE = /\.(jpe?g|png|webp|bmp|tiff?)$/i;

// ---------------- i18n -----------------------------------------------------------
// All UI strings live in web/i18n/<lang>.json (served from the embedded FS at /i18n/).
// en.json is the source of truth; other files may omit keys -> English fallback.
const LANGS = [
  ['en', 'English'], ['de', 'Deutsch'], ['fr', 'Français'], ['es', 'Español'],
  ['it', 'Italiano'], ['pt', 'Português'], ['nl', 'Nederlands'], ['pl', 'Polski'],
  ['cs', 'Čeština'], ['sk', 'Slovenčina'], ['sl', 'Slovenščina'], ['hr', 'Hrvatski'],
  ['bs', 'Bosanski'], ['sr', 'Српски'], ['mk', 'Македонски'], ['bg', 'Български'],
  ['el', 'Ελληνικά'], ['ro', 'Română'], ['hu', 'Magyar'], ['uk', 'Українська'],
  ['be', 'Беларуская'], ['ru', 'Русский'], ['tr', 'Türkçe'], ['sq', 'Shqip'],
  ['lt', 'Lietuvių'], ['lv', 'Latviešu'], ['et', 'Eesti'], ['fi', 'Suomi'],
  ['sv', 'Svenska'], ['nb', 'Norsk (bokmål)'], ['da', 'Dansk'], ['is', 'Íslenska'],
  ['ga', 'Gaeilge'], ['ca', 'Català'], ['eu', 'Euskara'], ['mt', 'Malti'],
];

const I18N = { lang: 'en', dict: {}, cache: new Map() }; // lang -> merged dict (en + lang)

async function loadDict(lang) {
  if (I18N.cache.has(lang)) return I18N.cache.get(lang);
  const res = await fetch(`/i18n/${lang}.json`);
  if (!res.ok) throw new Error(`HTTP ${res.status}`);
  let dict;
  if (lang === 'en') {
    dict = await res.json();
  } else {
    const en = I18N.cache.has('en') ? I18N.cache.get('en') : await loadDict('en'); // depth ≤ 2
    dict = Object.assign({}, en, await res.json());
  }
  I18N.cache.set(lang, dict);
  return dict;
}

function t(key, vars) {
  let s = (I18N.dict && I18N.dict[key]) || key; // missing key -> the key itself (visible bug, never silent)
  if (vars) for (const [k, v] of Object.entries(vars)) s = s.split(`{${k}}`).join(String(v));
  return s;
}

function i18nVars() {
  const maxMiB = typeof MAX_UPLOAD_BYTES === 'number' ? MAX_UPLOAD_BYTES / (1024 * 1024) : 64;
  return { maxMiB, maxUploadBytes: typeof MAX_UPLOAD_BYTES === 'number' ? MAX_UPLOAD_BYTES : maxMiB * 1024 * 1024 };
}
function applyStatic() {
  const vars = i18nVars();
  document.querySelectorAll('[data-i18n]').forEach((el) => { el.textContent = t(el.dataset.i18n, vars); });
  document.querySelectorAll('[data-i18n-ph]').forEach((el) => { el.placeholder = t(el.dataset.i18nPh, vars); });
  document.querySelectorAll('[data-i18n-title]').forEach((el) => { el.title = t(el.dataset.i18nTitle, vars); });
  document.querySelectorAll('[data-i18n-aria-label]').forEach((el) => { el.setAttribute('aria-label', t(el.dataset.i18nAriaLabel, vars)); });
}

function retranslateDynamic() { // JS-rendered regions that outlive a language switch
  if (!state.user) return;
  renderCaseList();
  if (state.results.length) scheduleRenderResults();
  paintAll(); // renders failed details in current language + retranslates keyed rows/status
}

async function setLang(lang, { silent = false } = {}) {
  let dict;
  try { dict = await loadDict(lang); }
  catch {
    if (!silent) toast(t('js.lang_unavailable'), 'error');
    for (const sel of document.querySelectorAll('.lang-select')) sel.value = I18N.lang; // don't show a language we can't render
    return false;
  }
  I18N.dict = dict;
  I18N.lang = lang;
  localStorage.setItem('sentinel-lang', lang);
  document.documentElement.lang = lang;
  applyStatic();
  for (const sel of document.querySelectorAll('.lang-select')) sel.value = lang;
  retranslateDynamic();
  return true;
}

function initLangSelects() {
  const opts = LANGS.map(([code, name]) => `<option value="${code}">${name}</option>`).join('');
  for (const sel of document.querySelectorAll('.lang-select')) {
    sel.innerHTML = opts;
    sel.value = I18N.lang || 'en';
    sel.addEventListener('change', () => setLang(sel.value));
  }
}

// ---------------- API helper -----------------------------------------------------

async function api(path, { method = 'GET', body, form } = {}) {
  const opts = { method, headers: {}, credentials: 'same-origin' };
  if (method !== 'GET') opts.headers['X-CSRF-Token'] = state.csrf;
  if (body !== undefined) {
    opts.headers['Content-Type'] = 'application/json';
    opts.body = JSON.stringify(body);
  }
  if (form) opts.body = form; // FormData — browser sets the multipart boundary
  const res = await fetch(path, opts);
  let data = null;
  try { data = await res.json(); } catch { /* non-JSON */ }
  if (!res.ok) throw new Error((data && data.error) || `HTTP ${res.status}`);
  return data;
}

// XHR wrapper for uploads: fetch cannot report request upload progress.
// Rejections carry .status (HTTP code) and, on 503, .retryAfter (seconds from the header),
// so callers can implement the documented "retry after Retry-After" backpressure contract.
const activeUploads = new Set(); // in-flight XHRs — aborted together when a batch is cancelled
const UPLOAD_TIMEOUT_MS = 120000; // bound a stalled connection so one image cannot hold a worker forever

function uploadWithProgress(path, form, onProgress, regSet) {
  const set = regSet || activeUploads;
  return new Promise((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    set.add(xhr);
    const fail = (msg, status, retryAfter) => {
      const e = new Error(msg);
      if (status != null) e.status = status;
      if (retryAfter != null) e.retryAfter = retryAfter;
      reject(e);
    };
    try {
      xhr.open('POST', path);
      xhr.timeout = UPLOAD_TIMEOUT_MS; // reject + free this worker; other queued images can continue
      xhr.setRequestHeader('X-CSRF-Token', state.csrf);
      xhr.upload.onprogress = (e) => {
        if (e.lengthComputable && onProgress) {
          const p = e.total ? e.loaded / e.total : 1;
          onProgress(Math.min(1, Math.max(0, p)));
        }
      };
      xhr.onload = () => {
        set.delete(xhr);
        let d = {};
        try { d = JSON.parse(xhr.responseText || '{}'); } catch { /* ignore */ }
        if (xhr.status >= 200 && xhr.status < 300) resolve(d);
        else fail(d.error || `HTTP ${xhr.status}`, xhr.status, parseRetryAfter(xhr.getResponseHeader('Retry-After')));
      };
      xhr.onerror = () => { set.delete(xhr); fail('network error'); };
      xhr.onabort = () => { set.delete(xhr); fail('cancelled'); };
      xhr.ontimeout = () => { set.delete(xhr); fail('request timed out'); };
      xhr.send(form);
    } catch (err) {
      set.delete(xhr); // synchronous open/send/setup failure — no event will clean up
      reject(err instanceof Error ? err : new Error(String(err)));
    }
  });
}

function parseRetryAfter(header) {
  const v = parseFloat(header); // the server sends whole seconds
  return Number.isFinite(v) && v > 0 ? v : null;
}

// ---------------- toasts -----------------------------------------------------------

function toast(msg, kind = 'success') {
  const el = document.createElement('div');
  el.className = `alert alert-${kind === 'error' ? 'danger' : kind} shadow small`;
  el.setAttribute('role', 'alert');
  el.textContent = msg;
  $('#toasts').appendChild(el);
  setTimeout(() => el.remove(), 4500);
}

// ---------------- auth ---------------------------------------------------------------

async function loadUploadLimit() {
  try {
    const config = await api('/api/v1/config');
    if (Number.isSafeInteger(config.max_upload_bytes) && config.max_upload_bytes > 0) MAX_UPLOAD_BYTES = config.max_upload_bytes;
  } catch { /* keep safe local fallback; server still enforces its authoritative limit */ }
}
async function boot() {
  initThemeToggle();
  try { I18N.dict = await loadDict('en'); } catch { /* dict stays empty; t() falls back to keys */ }
  const savedLang = (() => { try { return localStorage.getItem('sentinel-lang') || 'en'; } catch { return 'en'; } })();
  if (savedLang !== 'en') await setLang(savedLang, { silent: true }); // before any view renders
  initLangSelects();
  applyStatic();
  try {
    const me = await api('/api/auth/me');
    state.user = me.user;
    state.csrf = me.csrf_token;
    await showApp();
  } catch (e) {
    if (/authentication required/i.test(e.message)) showAuth();
    else toast(t('js.startup_failed', { err: e.message }), 'error');
  }
}

function showAuth() {
  $('#view-auth').classList.remove('d-none');
  $('#view-app').classList.add('d-none');
  // Registration is always available on this trusted network. On a fresh deployment
  // (no accounts yet) default to the Create-account tab so bootstrap is one click.
  api('/api/auth/status')
    .then((s) => { if (s.registration_open) activateTab('register'); })
    .catch(() => {});
}

function activateTab(which) {
  const btn = which === 'register' ? $('#tab-register-btn') : $('#tab-signin-btn');
  bootstrap.Tab.getOrCreateInstance(btn).show();
}

async function showApp() {
  $('#view-auth').classList.add('d-none');
  $('#view-app').classList.remove('d-none');
  $('#nav-user').textContent = `${state.user.name} · ${state.user.id}`;
  if (state.user.is_admin) $('#btn-admin').classList.remove('d-none');
  await loadUploadLimit();
  applyStatic();
  await loadCases();
}

function authError(msg) {
  const el = $('#auth-error');
  el.textContent = msg;
  el.classList.remove('d-none');
}

$('#form-login').addEventListener('submit', async (e) => {
  e.preventDefault();
  try {
    const data = await api('/api/auth/login', {
      method: 'POST',
      body: { officer_id: $('#login-id').value.trim(), password: $('#login-password').value },
    });
    state.user = data.user;
    state.csrf = data.csrf_token;
    authError('');
    await showApp();
  } catch (err) { authError(err.message); }
});

$('#form-register').addEventListener('submit', async (e) => {
  e.preventDefault();
  const pw = $('#reg-password').value;
  if (pw.length < 8) { authError(t('auth.password_min8')); return; }
  if (pw !== $('#reg-password2').value) { authError(t('auth.passwords_mismatch')); return; }
  try {
    const data = await api('/api/auth/register', {
      method: 'POST',
      body: {
        officer_id: $('#reg-id').value.trim(),
        name: $('#reg-name').value.trim(),
        password: pw,
      },
    });
    toast(t(data.user.is_admin ? 'js.admin_created' : 'js.account_created'));
    activateTab('signin');
    $('#login-id').value = $('#reg-id').value.trim();
  } catch (err) { authError(err.message); }
});

$('#btn-logout').addEventListener('click', async () => {
  try { await api('/api/auth/logout', { method: 'POST' }); } catch { /* ignore */ }
  location.reload();
});

// ---------------- cases ------------------------------------------------------------------

async function loadCases() {
  state.cases = (await api('/api/v1/cases')).cases;
  renderCaseList();
}

function roleBadge(role) {
  return `<span class="badge badge-role-${role} ms-2">${t(`role.${role}`)}</span>`;
}

function effectiveCaseIDs() {
  // multi-case selection (via sidebar checkboxes) wins; otherwise the single open case
  const ids = state.caseSet.size ? [...state.caseSet] : (state.currentCase ? [state.currentCase] : []);
  return [...new Set(ids)];
}

function renderCaseList() {
  const ul = $('#case-list');
  ul.innerHTML = '';
  for (const c of state.cases) {
    const li = document.createElement('li');
    li.className = `list-group-item list-group-item-action case-item px-3 py-2 ${c.id === state.currentCase ? 'active' : ''}`;
    li.innerHTML = `<div class="d-flex align-items-center">
        <input class="form-check-input me-2 case-check" type="checkbox" value="${c.id}" aria-label="${escapeHtml(c.name)}">
        <span class="text-truncate">${escapeHtml(c.name)}</span>
        <span class="badge text-bg-primary ms-auto d-none upload-badge" data-upload-badge="${c.id}"></span>
      </div>
      <div class="small text-muted-sentinel mono">${t('cases.images_n', { n: c.image_count })} · ${roleBadge(c.role)}</div>`;
    li.addEventListener('click', (e) => {
      if (e.target.closest('.case-check')) return; // checkbox handles its own toggle
      openCase(c.id);
    });
    li.querySelector('.case-check').addEventListener('change', (e) => {
      e.stopPropagation();
      if (e.target.checked) state.caseSet.add(c.id); else state.caseSet.delete(c.id);
      renderCaseList();
    });
    // reflect the current selection (re-renders after lang switch / reload must not clear it)
    li.querySelector('.case-check').checked = state.caseSet.has(c.id);
    ul.appendChild(li);
  }
  updateSidebarBadges(); // fresh DOM — re-apply any running-upload badges
}

function escapeHtml(s) {
  return String(s ?? '').replace(/[&<>"']/g, (ch) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[ch]));
}

async function openCase(id) {
  state.currentCase = id;
  const c = state.cases.find((x) => x.id === id);
  if (!c) return;
  state.role = c.role;
  state.imageMeta.clear();
  state.results = [];
  state.selected.clear();
  state.caseSet = new Set(); // opening a case resets the cross-case selection
  // NOTE: batches are keyed per case and keep running when you switch — repaint so this
  // case's panel/dock/badges reflect whatever is already in flight for it.
  paintAll();

  $('#workspace-empty').classList.add('d-none');
  $('#workspace').classList.remove('d-none');
  $('#ws-case-name').textContent = c.name;
  const badge = $('#ws-role-badge');
  badge.textContent = c.role;
  badge.className = `badge ms-2 badge-role-${c.role}`;
  $('#btn-share').classList.toggle('d-none', c.role !== 'owner');
  $('#btn-delete-case').classList.toggle('d-none', c.role !== 'owner');

  renderCaseList();
  switchTab('index');
  clearResults();
  try {
    const imgs = (await api(`/api/v1/cases/${id}/images`)).images;
    for (const im of imgs) state.imageMeta.set(im.id, { filename: im.filename, original_name: im.original_name, caption: im.caption });
  } catch { /* non-fatal */ }
}

$('#btn-new-case').addEventListener('click', async () => {
  const name = prompt(t('js.case_name_prompt'));
  if (!name || !name.trim()) return;
  try {
    await api('/api/v1/cases', { method: 'POST', body: { name: name.trim() } });
    toast(t('js.case_created'));
    await loadCases();
  } catch (err) { toast(err.message, 'error'); }
});

$('#btn-delete-case').addEventListener('click', async () => {
  const c = state.cases.find((x) => x.id === state.currentCase);
  if (!c) return;
  if (!confirm(t('js.delete_case_confirm', { name: c.name }))) return;
  // In-progress indicator: the button itself becomes a spinner while the DELETE runs —
  // deleting a case with many images can take a moment and the user needs feedback NOW,
  // not only when it finishes. The button stays disabled so double-clicks can't race.
  const btn = $('#btn-delete-case');
  const originalHtml = btn.innerHTML;
  btn.disabled = true;
  btn.setAttribute('aria-busy', 'true');
  btn.innerHTML = `<span class="spinner-border spinner-border-sm me-1" role="status" aria-hidden="true"></span>${escapeHtml(t('js.deleting_case'))}`;
  try {
    cancelBatch(c.id); // stop any uploads still targeting this case before the server deletes it
    await api(`/api/v1/cases/${c.id}`, { method: 'DELETE' });
    toast(t('js.case_deleted'));
    state.currentCase = null;
    state.results = [];
    clearResults();
    paintAll();
    $('#workspace').classList.add('d-none');
    $('#workspace-empty').classList.remove('d-none');
    await loadCases(); // refresh the sidebar from the server — a stale renderCaseList() left the deleted case clickable
  } catch (err) { toast(err.message, 'error'); }
  finally {
    btn.disabled = false;
    btn.removeAttribute('aria-busy');
    btn.innerHTML = originalHtml;
  }
});

// ---------------- tabs ---------------------------------------------------------------------

function switchTab(name) {
  for (const t of ['index', 'search']) {
    $(`#tab-${t}`).classList.toggle('d-none', t !== name);
    $(`#tab-btn-${t}`).classList.toggle('active', t === name);
  }
}
$('#tab-btn-index').addEventListener('click', () => switchTab('index'));
$('#tab-btn-search').addEventListener('click', () => switchTab('search'));

// ---------------- indexing (drag & drop upload queue) ------------------------------------------

const dz = $('#dropzone');
dz.addEventListener('dragover', (e) => { e.preventDefault(); dz.classList.add('dragover'); });
dz.addEventListener('dragleave', () => dz.classList.remove('dragover'));
$('#btn-browse').addEventListener('click', () => $('#file-input').click());
$('#file-input').addEventListener('change', (e) => {
  const files = Array.from(e.target.files || []);
  const caseId = state.currentCase;
  e.target.value = '';
  void enqueueFiles(files, caseId).catch((err) => toast(err.message || String(err), 'error'));
});

dz.addEventListener('drop', async (e) => {
  e.preventDefault();
  dz.classList.remove('dragover');
  const caseId = state.currentCase; // folder scans are async; don't retarget a later case switch
  // Snapshot DataTransfer synchronously; browser entries/files can become invalid after awaiting.
  const transfer = e.dataTransfer || {};
  if (transfer.items && transfer.items.length && transfer.items[0].webkitGetAsEntry) {
    const sources = Array.from(transfer.items); // no spread into push
    try { await scanDropEntries(sources, caseId); }
    catch (err) { toast(err?.message || String(err), 'error'); }
  } else {
    const files = Array.from(transfer.files || []); // no argument-list exhaustion on huge drops
    try { await enqueueFiles(files, caseId); } // classification happens inside; target case at drop time
    catch (err) { toast(err?.message || String(err), 'error'); }
  }
});

const SCAN_CHUNK_SIZE = 200; // bounded per-scan work; rendering remains aggregate-only

async function scanDropEntries(items, caseId) {
  if (!caseId) { toast(t('js.select_case_first'), 'error'); return; }
  const b = getBatch(caseId);
  const scanToken = beginScan(b);
  const ctx = { caseId, b, scanToken };
  let chunk = [];
  let skippedThisScan = 0;

  const flushChunk = async () => {
    if (!scanValid(ctx) || !chunk.length) return;
    const current = chunk;
    chunk = []; // ownership transferred; don't retain scanned arrays longer than needed
    const result = await stageFileChunk(b, current, ctx);
    skippedThisScan += result.skipped;
    paintAll('scan', 'panel', 'dock', 'failed', 'start');
  };

  try {
    for (const item of items) {
      if (!scanValid(ctx)) return;
      const getAsEntry = item.webkitGetAsEntry || item.getAsEntry;
      const entry = getAsEntry ? getAsEntry.call(item) : null;
      if (entry) {
        await scanEntryChunked(entry, '', ctx, async (file) => {
          chunk.push(file);
          if (chunk.length >= SCAN_CHUNK_SIZE) { await flushChunk(); await yieldToEventLoop(); }
        }, async (name, reason) => { if (await stageSkipped(b, name, reason, ctx)) skippedThisScan++; });
      } else if (item.kind === 'file') {
        let file = null;
        try { file = item.getAsFile ? item.getAsFile() : null; } catch { file = null; }
        if (file) {
          chunk.push(file);
          if (chunk.length >= SCAN_CHUNK_SIZE) { await flushChunk(); await yieldToEventLoop(); }
        } else if (await stageSkipped(b, item.name || 'file', 'unreadable file', ctx)) skippedThisScan++;
      }
    }
    await flushChunk();
    if (skippedThisScan && scanValid(ctx)) toast(t('js.non_images_skipped', { n: skippedThisScan }), 'warning');
  } finally { endScan(ctx); }
}

async function scanEntryChunked(entry, path, ctx, onFile, onSkipped) {
  if (!scanValid(ctx) || !entry) return;
  const name = entry.name || path || 'file';
  if (entry.isFile) {
    let file = null;
    try {
      file = await new Promise((resolve, reject) => {
        let settled = false;
        const ok = (f) => { if (!settled) { settled = true; resolve(f); } };
        const fail = (err) => { if (!settled) { settled = true; reject(err || new Error('unreadable file')); } };
        try { entry.file(ok, fail); } catch (err) { fail(err); }
      });
    } catch (err) {
      await onSkipped(path + name, `unreadable file: ${err?.message || err}`);
      return;
    }
    if (!scanValid(ctx)) return;
    if (file) await onFile(file);
    else await onSkipped(path + name, 'unreadable file');
    return;
  }
  if (!entry.isDirectory) return;

  let reader;
  try { reader = entry.createReader(); }
  catch (err) { await onSkipped(path + name, `unreadable directory: ${err?.message || err}`); return; }
  const directoryPath = path + name + '/';
  // readEntries returns chunks (commonly ≤100); loop until empty, process children as they arrive.
  for (;;) {
    if (!scanValid(ctx)) return;
    let children;
    try {
      children = await new Promise((resolve, reject) => {
        let settled = false;
        const ok = (list) => { if (!settled) { settled = true; resolve(Array.from(list || [])); } };
        const fail = (err) => { if (!settled) { settled = true; reject(err || new Error('unreadable directory')); } };
        try { reader.readEntries(ok, fail); } catch (err) { fail(err); }
      });
    } catch (err) {
      await onSkipped(path + name, `unreadable directory: ${err?.message || err}`);
      return;
    }
    if (!scanValid(ctx)) return;
    if (!children.length) break;
    for (const child of children) {
      if (!scanValid(ctx)) return;
      await scanEntryChunked(child, directoryPath, ctx, onFile, onSkipped); // iterative reads; bounded output chunks
    }
  }
}

// Compatibility helper: accumulate using a loop, never files.push(...Array.from(...)). New intake uses
// scanDropEntries(), which streams SCAN_CHUNK_SIZE files instead of accumulating a whole directory.
async function walkEntry(entry, path, out) {
  const target = out || [];
  await scanEntryChunked(entry, path || '', { cancelled: false, b: { cancelled: false }, scanToken: 0 }, async (file) => { target.push(file); }, async () => {});
  return target;
}

function scanValid(ctx) {
  if (!ctx || ctx.cancelled || ctx.b?.cancelled) return false;
  if (ctx.caseId) return batches.get(ctx.caseId) === ctx.b;
  return !!ctx.b;
}
function beginScan(b) {
  if (!(b.scanDepth || 0)) { b.scanSeen = 0; b.scanReady = 0; b.scanSkipped = 0; }
  b.scanDepth = (b.scanDepth || 0) + 1;
  b.scanToken = (b.scanToken || 0) + 1;
  paintAll('scan', 'panel', 'dock', 'start');
  return b.scanToken;
}
function endScan(ctx) {
  const b = ctx.b;
  if (!scanValid(ctx)) return;
  b.scanDepth = Math.max(0, (b.scanDepth || 0) - 1);
  paintAll('scan', 'panel', 'dock', 'failed', 'start');
  if (b.scanDepth === 0) { pumpUploads(); maybeFinishBatch(b); }
}
async function stageFileChunk(b, files, ctx = {}) {
  const valid = [];
  let skipped = 0;
  let ready = 0;
  for (const file of files) {
    if (ctx && !scanValid(ctx)) return { seen: 0, ready, skipped };
    b.scanSeen = (b.scanSeen || 0) + 1;
    if (!file) { pushFailed(b, 'file', 'unreadable file', 'skipped_unreadable'); b.scanSkipped = (b.scanSkipped || 0) + 1; skipped++; continue; }
    if (!IMAGE_EXT_RE.test(file.name || '')) { pushFailed(b, file.name || 'file', t('index.reason_not_image'), 'skipped_unsupported'); b.scanSkipped = (b.scanSkipped || 0) + 1; skipped++; continue; }
    else if (file.size > MAX_UPLOAD_BYTES) { pushFailed(b, file.name || 'file', t('index.reason_too_large', i18nVars()), 'skipped_too_large'); b.scanSkipped = (b.scanSkipped || 0) + 1; skipped++; continue; }
    valid.push({ file, retries: 0, uploadSentCounted: false, localId: `upload-${Date.now()}-${Math.random().toString(36).slice(2)}` });
  }
  // `valid` is per chunk; stage valid files even when this chunk had invalid siblings.
  for (const item of valid) {
    if (ctx && !scanValid(ctx)) return { seen: 0, ready, skipped };
    b.pendingFiles.push(item);
    b.total++;
    b.scanReady = (b.scanReady || 0) + 1;
    ready++;
  }
  if (b.started) pumpUploads();
  return { seen: files.length, ready, skipped };
}

async function stageSkipped(b, name, reason, ctx, kind = 'skipped_unreadable') {
  if (!scanValid(ctx)) return false;
  b.scanSeen = (b.scanSeen || 0) + 1;
  b.scanSkipped = (b.scanSkipped || 0) + 1;
  pushFailed(b, name || 'file', reason, kind);
  paintAll('scan', 'panel', 'dock', 'failed', 'start');
  return true;
}

async function yieldToEventLoop() {
  if (globalThis.scheduler && typeof globalThis.scheduler.yield === 'function') return globalThis.scheduler.yield();
  await new Promise((resolve) => setTimeout(resolve, 0));
}

// The UI never lists individual files of a dropped batch — only how many are ready/loaded,
// how many failed, and a progress bar driven by server-side indexed count once the user has
// explicitly started the batch. Uploads go through a small worker pool so a 500-file drop
// doesn't open 500 parallel connections; transient 502/503 errors are retried per Retry-After.
//
// MULTIPLE CASES AT ONCE: batches live in a Map keyed by case id, so dropping files into
// case A, switching to case B and dropping more keeps BOTH queues running — switching cases
// never cancels or resets another case's uploads. One shared poller refreshes every active
// batch through the batched /cases/progress endpoint (a single request for all cases), and
// the fixed "active uploads" dock shows progress for every case, wherever the user is.

const UPLOAD_CONCURRENCY = 6;   // in-flight uploads ACROSS ALL cases at once (the embedder sheds load itself)
const PROGRESS_POLL_MS = 1000;  // refresh interval for the batched progress poll
const MAX_503_RETRIES = 8;      // per-file retries on transient upstream errors before counting as failed
let MAX_UPLOAD_BYTES = 64 * 1024 * 1024; // fallback; server /api/v1/config supplies authoritative max_upload_bytes
const FAILED_LIST_CAP = 200;    // entries kept per batch's failure list (older overflow is counted, not shown)

const batches = new Map(); // caseId -> batch object (getBatch); several cases may upload concurrently
let pollTimer = null;      // single setInterval covering every unfinished batch
let progressRequestInFlight = false; // never overlap slow progress responses on the 1s timer

function newBatch(caseId) {
  return {
    caseId,
    total: 0,            // files in this batch
    ok: 0,               // uploads that finished with 2xx
    failed: 0,           // uploads that failed after retries + files skipped at enqueue time
    failedList: [],      // rendered capped {name, reason, kind, retryable}; full counts retained separately
    failedLog: [],       // per-batch terminal + skipped records; rendered list is capped at FAILED_LIST_CAP
    failedOverflow: 0,   // failures beyond FAILED_LIST_CAP (rendered as "+N more")
    failedVersion: 0,    // rendering version; numeric progress ticks don't rebuild failed details
    retrySources: new Map(), // terminal retryable valid images; invalid-only files are never retryable
    uploadSent: 0,       // images whose complete request body was sent in at least one attempt
    baseline: null,      // server-side indexed count when the batch was created (delta = this batch)
    serverIndexed: null, // latest polled indexed count for the case
    pendingFiles: [],    // {file, retries} staged or queued but not started
    scanDepth: 0,        // concurrently scanning directory/file additions; finish waits for these
    scanToken: 0,        // invalidates late reads + chunks after cancellation / replacement
    scanSeen: 0,         // aggregate files seen in current scan cycle
    scanReady: 0,        // valid images added in current scan cycle
    scanSkipped: 0,      // invalid + unreadable + too-large files in current scan cycle
    inFlight: 0,         // uploads currently running (incl. ones waiting out a Retry-After)
    inFlightItems: new Set(), // per-image upload progress; XHRs themselves live in xhrs
    xhrs: new Set(),     // this batch's in-flight XHRs — cancelBatch aborts ONLY these
    retryTimers: new Set(), // scheduled retries; cancellation clears them + invalidates late callbacks
    started: false,      // user has explicitly released pendingFiles for uploading/indexing
    finished: false,
    cancelled: false,
    hideTimer: null,     // delayed removal from the map after completion
  };
}

// Active batch for this case, or a fresh one. The baseline (server count when the batch is
// created) is fetched through the SAME batched endpoint the poller uses; a new batch costs
// one extra request.
function getBatch(caseId) {
  let b = batches.get(caseId);
  if (b && !b.cancelled && !b.finished) return b;
  clearTimeout(b?.hideTimer);
  b = newBatch(caseId);
  batches.set(caseId, b);
  api(`/api/v1/cases/progress?cases=${caseId}`)
    .then((d) => { const cur = batches.get(caseId); if (cur === b && !b.finished) b.baseline = d.counts?.[caseId] ?? 0; })
    .catch(() => {});
  return b;
}

function totalInFlight() {
  let n = 0;
  for (const b of batches.values()) n += b.inFlight;
  return n;
}

// done-count for one batch: server delta (indexed now − baseline at start) vs. local
// completions, take the larger so the bar never moves backwards while a poll lags behind
// a just-finished upload. Client-side truth once the batch is finished.
function batchDone(b) {
  if (b.finished) return b.ok;
  const serverDone = b.serverIndexed != null && b.baseline != null
    ? Math.max(0, b.serverIndexed - b.baseline) : 0;
  return Math.min(b.total, Math.max(b.ok, serverDone));
}

function batchRunning(b) {
  return b.started && !b.finished && !b.cancelled && (b.pendingFiles.length > 0 || b.inFlight > 0);
}

async function enqueueFiles(files, caseId = state.currentCase) {
  if (!caseId) { toast(t('js.select_case_first'), 'error'); return; }
  const list = Array.from(files || []);
  if (!list.length) return;
  const b = getBatch(caseId);
  const scanToken = beginScan(b);
  const ctx = { caseId, b, scanToken };
  let skippedThisScan = 0;
  try {
    for (let i = 0; i < list.length; i += SCAN_CHUNK_SIZE) {
      if (!scanValid(ctx)) return;
      const chunk = list.slice(i, i + SCAN_CHUNK_SIZE); // copy only one bounded chunk, not the full batch
      const result = await stageFileChunk(b, chunk, ctx);
      skippedThisScan += result.skipped;
      paintAll('scan', 'panel', 'dock', 'failed', 'start');
      if (i + SCAN_CHUNK_SIZE < list.length) await yieldToEventLoop();
    }
    // One aggregate warning per scan + case, never one per chunk. Valid siblings are staged.
    if (skippedThisScan && scanValid(ctx)) toast(t('js.non_images_skipped', { n: skippedThisScan }), 'warning');
  } finally { endScan(ctx); }
  if (b.started) { startPolling(); pumpUploads(); }
  // Otherwise wait for explicit Start indexing. `endScan` cannot accidentally release staged files.
}

// Record a failure/skip in one batch's list. The list is capped so a pathological drop
// can't balloon the DOM; overflow is counted and rendered as "+N more".
function failureExplanation(kind = '') {
  if (kind === 'failed_embedder_busy_exhausted' || kind === 'failed_server_busy') return t('index.error_hint_503');
  if (kind === 'failed_embedder_unavailable') return t('index.error_hint_502');
  if (kind === 'failed_server_rejected' || kind === 'failed_content_mismatch' || String(kind).startsWith('skipped')) return t('index.error_hint_4xx');
  if (kind === 'failed_network') return t('index.error_hint_network');
  if (kind === 'failed_timeout') return t('index.error_hint_timeout');
  if (kind === 'failed_server' || kind === 'failed_unknown') return t('index.error_hint_server');
  return '';
}
function rebuildFailedLists(b) {
  const log = b.failedLog ||= [];
  b.failedList = log.slice(0, FAILED_LIST_CAP); // rendered output remains capped
  b.failedOverflow = Math.max(0, log.length - b.failedList.length);
  b.failedVersion = (b.failedVersion || 0) + 1;
}
function pushFailed(b, name, reason, kind = 'failed', retryable = false, extra = {}) {
  b.failed++; // counter matches terminal + skipped entries; `total` counts valid images only
  const entry = { name, reason, kind, retryable: !!retryable, ...extra };
  if (b.failedLog) {
    b.failedLog.push(entry);
    rebuildFailedLists(b);
  } else {
    // Backwards-compatible callers constructing a batch without failedLog.
    if (b.failedList.length < FAILED_LIST_CAP) b.failedList.push(entry);
    else b.failedOverflow++;
    b.failedVersion = (b.failedVersion || 0) + 1;
  }
}

// Release this case's staged files. The guard makes repeated clicks / events harmless.
function startIndexing() {
  const caseId = state.currentCase;
  if (!caseId) return;
  const b = batches.get(caseId);
  if (!b || b.started || b.finished || b.cancelled || !b.pendingFiles.length) return;

  b.started = true; // synchronous guard before any async work can re-enter
  startPolling();
  paintAll();
  pumpUploads();
}

// Global worker pool across ALL started case batches: fill free slots from every queue.
// Round-robin over the Map keeps cases fair — one huge drop can't starve the others indefinitely.
function pumpUploads() {
  for (const b of batches.values()) {
    if (!b.started || b.cancelled || b.finished) continue; // staged cases are not released accidentally
    while (b.started && !b.cancelled && !b.finished && totalInFlight() < UPLOAD_CONCURRENCY && b.pendingFiles.length) {
      runUpload(b, b.pendingFiles.shift());
    }
    if (totalInFlight() >= UPLOAD_CONCURRENCY) break;
  }
}

function clearSkipped(caseId) {
  const b = batches.get(caseId);
  if (!b) return;
  const log = b.failedLog || [];
  const removable = log.filter((x) => String(x.kind || '').startsWith('skipped') || String(x.kind || '').startsWith('invalid'));
  if (!removable.length) return;
  b.failedLog = log.filter((x) => !(String(x.kind || '').startsWith('skipped') || String(x.kind || '').startsWith('invalid')));
  b.failed = Math.max(0, (b.failed || 0) - removable.length);
  rebuildFailedLists(b);
  paintAll('panel', 'dock', 'failed', 'start');
}
function removeFailed(caseId) {
  const b = batches.get(caseId);
  if (!b) return;
  const log = b.failedLog || [];
  const removable = log.filter((x) => !String(x.kind || '').startsWith('skipped'));
  if (!removable.length) return;
  b.failedLog = log.filter((x) => String(x.kind || '').startsWith('skipped'));
  b.failed = Math.max(0, (b.failed || 0) - removable.length);
  b.retrySources?.clear(); // retryable failed sources are exactly `removable`; no invalid source exists
  rebuildFailedLists(b);
  paintAll('panel', 'dock', 'failed', 'start');
}
function downloadFailedList(caseId) {
  const b = batches.get(caseId);
  if (!b) return;
  const rows = [['name', 'kind', 'reason', 'retryable', 'case_id']];
  const caseIdForRows = caseId;
  for (const it of (b.failedLog || b.failedList || [])) rows.push([it.name || '', it.kind || '', it.reason || '', String(!!it.retryable), caseIdForRows]);
  if (!(b.failedLog || b.failedList || []).length && b.failedOverflow) rows.push(['', '', `+${b.failedOverflow} not shown`, '', caseId]);
  const csv = rows.map((row) => row.map((v) => `"${String(v).replaceAll('"', '""')}"`).join(',')).join('\r\n');
  void saveBlob(new Blob([csv], { type: 'text/csv;charset=utf-8' }), 'failed-files.csv');
}
function retrySourceKey(item) { return item.localId || `${item.file?.name || 'file'}:${item.file?.size || 0}`; }
function isRetryableError(err) {
  return err?.status === 503 || err?.status === 502 || err?.status === 500
    || err?.message === 'network error' || err?.message === 'request timed out'
    || err?.message === 'server busy' || err?.message === 'embedder busy' || err?.message === 'embedder unavailable';
}
function failureKind(err) {
  if (err?.message === 'request timed out') return 'failed_timeout';
  if (err?.message === 'network error') return 'failed_network';
  if (err?.status === 503) return 'failed_embedder_busy_exhausted';
  if (err?.status === 502) return 'failed_embedder_unavailable';
  if (err?.status >= 400 && err?.status < 500) return 'failed_server_rejected';
  if (err?.status >= 500) return 'failed_server';
  return 'failed_unknown';
}

async function runUpload(b, item, retrying = false) {
  const caseId = b.caseId; // captured: cancel or batch replacement invalidates this upload's bookkeeping
  // Covers retries scheduled before cancellation / batch replacement, not just pumpUploads().
  if (!b.started || b.cancelled || b.finished || batches.get(caseId) !== b) return;
  if (!retrying) { // retries reuse the slot retained while waiting out Retry-After
    b.inFlight++;
    item.uploadProgress = 0;
  } else item.uploadProgress = 0; // re-send body; historical uploadSent isn't double-counted
  item.phase = retrying ? 'retrying' : 'uploading';
  item.retryScheduled = false;
  item.retryAt = null;
  (b.inFlightItems ||= new Set()).add(item);
  try {
    const fd = new FormData();
    fd.append('file', item.file);
    await uploadWithProgress(`/api/v1/cases/${caseId}/index`, fd, (p) => {
      item.uploadProgress = p;
      item.phase = p >= 1 ? 'embedding' : 'uploading';
      if (p >= 1 && !item.uploadSentCounted) {
        item.uploadSentCounted = true;
        b.uploadSent = (b.uploadSent || 0) + 1; // request body sent; embedding may still be running
      }
      paintAll('panel', 'dock', 'sidebar'); // numeric in-place; independently tracks embedding completion
    }, b.xhrs);
    if (batches.get(caseId) !== b || b.cancelled) return; // stale — a newer batch owns this case now
    b.ok++;
    item.phase = 'completed';
    item.retrying = false; item.retryScheduled = false; item.retryAt = null;
  } catch (err) {
    if (batches.get(caseId) !== b || b.cancelled) return; // aborted or superseded: not counted
    if ((err.status === 503 || err.status === 502) && item.retries < MAX_503_RETRIES) {
      // Server shed load / embedder briefly unavailable — wait the suggested delay, then retry.
      // The file keeps its in-flight slot so total pressure stays bounded while it waits.
      item.retries++;
      item.retryAttempt = item.retries;
      item.retryScheduled = true;
      item.retrying = true;
      item.phase = 'retrying';
      item.uploadProgress = 0; // retry re-sends body; aggregate uploadSent isn't incremented twice
      item.retryAfter = err.retryAfter || null;
      item.retryReason = err.message || null;
      item.retryStatus = err.status || null;
      const waitMs = Math.min(15000, (err.retryAfter || 1) * 1000);
      item.retryAt = Date.now() + waitMs;
      let retryTimer;
      retryTimer = setTimeout(() => {
        (b.retryTimers ||= new Set()).delete(retryTimer);
        if (item.retryTimer === retryTimer) item.retryTimer = null;
        runUpload(b, item, true);
      }, waitMs); // retain this attempt's in-flight slot
      (b.retryTimers ||= new Set()).add(retryTimer);
      item.retryTimer = retryTimer;
      paintAll('panel', 'dock', 'sidebar', 'start');
      return;
    }
    const retryable = isRetryableError(err); // permanent invalid + 4xx + unknown failures aren't retried
    const kind = failureKind(err);
    const retryKey = retrySourceKey(item);
    pushFailed(b, item.file.name, err.message, kind, retryable, { retryKey }); // verbatim per-file reason
    if (retryable) (b.retrySources ||= new Map()).set(retryKey, item);
    item.phase = 'failed';
    item.retrying = false; item.retryScheduled = false; item.retryAt = null;
    item.error = err.message || 'unknown error'; item.errorStatus = err.status || null;
  }
  b.inFlightItems.delete(item);
  b.inFlight--;
  paintAll();
  pumpUploads();
  maybeFinishBatch(b);
}

function maybeFinishBatch(b) {
  if (batches.get(b.caseId) !== b || !b.started || b.cancelled || b.finished) return;
  if (b.pendingFiles.length > 0 || b.inFlight > 0 || (b.scanDepth || 0) > 0) return;
  b.finished = true;
  paintAll();
  toast(b.failed ? t('index.done_partial', { ok: b.ok, failed: b.failed }) : t('index.done_all', { n: b.ok }),
        b.failed ? 'warning' : 'success');
  loadCases().catch(() => {}); // refresh the sidebar's image counts from the server
  b.hideTimer = setTimeout(() => {
    if (batches.get(b.caseId) !== b) return; // a newer/cancelled batch owns this case now
    batches.delete(b.caseId);
    paintAll();
  }, 5000); // keep the summary visible briefly, then clear
}

// --- progress polling (server-side truth, ONE batched request for all cases) -----------------

function startPolling() {
  if (pollTimer != null) return; // one shared interval covers every active batch
  refreshProgress();
  pollTimer = setInterval(refreshProgress, PROGRESS_POLL_MS);
}

function stopPollingIfIdle() {
  const anyRunning = [...batches.values()].some(batchRunning);
  if (!anyRunning && pollTimer != null) { clearInterval(pollTimer); pollTimer = null; }
}

async function refreshEmbedderHealth() {
  if (healthRequestInFlight) return;
  healthRequestInFlight = true;
  try {
    const d = await api('/healthz');
    embedderHealth = { ...embedderHealth, ...(d || {}), checkedAt: Date.now() };
  } catch { embedderHealth = { ...embedderHealth, embedder: 'down', checkedAt: Date.now() }; }
  finally { healthRequestInFlight = false; paintAll('dock'); }
}

async function refreshProgress() {
  const live = [...batches.values()].filter((b) => b.started && !b.finished && !b.cancelled);
  if (!live.length) { stopPollingIfIdle(); return; }
  void refreshEmbedderHealth(); // no separate per-case timer; no overlapping health checks
  if (progressRequestInFlight) return; // a slow response must not create an overlapping-request backlog
  progressRequestInFlight = true;
  try {
    // One request for every started case — progress stays visible at a steady interval no
    // matter how many cases are uploading or which one is open; staged cases are excluded.
    const d = await api(`/api/v1/cases/progress?cases=${live.map((b) => b.caseId).join(',')}`);
    for (const b of live) {
      if (batches.get(b.caseId) === b && b.started && !b.finished && !b.cancelled) b.serverIndexed = d.counts?.[b.caseId] ?? null;
    }
  } catch { /* keep the last known values — the bars just update a beat later */ }
  finally { progressRequestInFlight = false; }
  paintAll();
}

// --- painting ---------------------------------------------------------------------------------

// Repaint everything batch-related. Bursts (XHR progress, scanning, retries, polling) are
// coalesced into one animation frame; only dirty regions are repainted. paintAllSync() is kept
// for deterministic tests and discrete callers that explicitly need an immediate repaint.
const PAINT_REGIONS = ['panel', 'dock', 'sidebar', 'start', 'scan', 'failed'];
let paintQueued = false;
let paintDirty = new Set();

function paintAll(...regions) {
  const list = regions.length ? regions : PAINT_REGIONS;
  for (const region of list) paintDirty.add(region);
  if (paintQueued) return;
  paintQueued = true;
  const frame = globalThis.requestAnimationFrame || ((fn) => setTimeout(fn, 16));
  frame(() => { paintQueued = false; flushPaintAll(); });
}

function flushPaintAll() {
  const dirty = paintDirty;
  paintDirty = new Set();
  if (dirty.has('panel') || dirty.has('scan') || dirty.has('failed')) paintBatchPanel();
  if (dirty.has('dock')) renderDock();
  if (dirty.has('sidebar')) updateSidebarBadges();
  if (dirty.has('start')) paintStartIndexingButton();
}

function paintAllSync() {
  paintBatchPanel();
  renderDock();
  updateSidebarBadges();
  paintStartIndexingButton();
}

function setTextIfChanged(el, value) {
  if (!el) return;
  value = String(value ?? '');
  if (el.textContent !== value) el.textContent = value;
}
function setAttrIfChanged(el, name, value) {
  if (!el) return;
  value = String(value ?? '');
  if (el.getAttribute(name) !== value) el.setAttribute(name, value);
}
function setWidthIfChanged(el, pct) {
  if (!el) return;
  const value = `${Math.max(0, Math.min(100, Number(pct) || 0))}%`;
  if (el.style.width !== value) el.style.width = value;
}
function setClassIfChanged(el, name, on) { if (el) el.classList.toggle(name, !!on); }

function paintStartIndexingButton() {
  const btn = $('#btn-start-indexing');
  if (!btn) return;
  const b = state.currentCase ? batches.get(state.currentCase) : null;
  const canStart = !!b && !b.started && !b.finished && !b.cancelled && b.pendingFiles.length > 0;
  const scanning = !!b && (b.scanDepth || 0) > 0;
  const staged = !!b && !b.started && !b.finished && !b.cancelled;
  let reasonKey = 'index.start_reason_add';
  if (scanning) reasonKey = 'index.start_reason_scanning';
  else if (canStart) reasonKey = 'index.start_reason_ready';
  else if (b?.started && !b.finished && !b.cancelled) reasonKey = 'index.start_reason_started';
  else if (b?.finished) reasonKey = 'index.start_reason_finished';
  else if (b?.cancelled) reasonKey = 'index.start_reason_cancelled';
  else if (staged && b.failed) reasonKey = 'index.start_reason_invalid'; // invalid + ready distinction rendered in panel
  btn.disabled = !canStart;
  btn.setAttribute('aria-busy', b && batchRunning(b) ? 'true' : 'false');
  btn.setAttribute('aria-describedby', 'btn-start-indexing-reason');
  const reason = $('#btn-start-indexing-reason');
  if (reason) setTextIfChanged(reason, t(reasonKey, { n: b?.pendingFiles.length || 0, skipped: b?.failed || 0 }));
}

let renderedFailedSignature = '';

function failedSignature(b) {
  if (!b) return '';
  return JSON.stringify({
    caseId: b.caseId,
    list: b.failedList || [],
    overflow: b.failedOverflow || 0,
    lang: I18N.lang,
  });
}

let renderedSpeechSignature = '';
let embedderHealth = { status: 'unknown', embedder: 'unknown', db: 'unknown', checkedAt: 0 };
let healthRequestInFlight = false;
function announceSpeechOnce(signature, message) {
  if (signature === renderedSpeechSignature) return;
  renderedSpeechSignature = signature;
  setTextIfChanged($('#upload-live-region'), message);
}

function paintBatchPanel() {
  const panel = $('#upload-progress');
  if (!panel) return;
  const b = state.currentCase ? batches.get(state.currentCase) : null;
  if (!b || (b.total === 0 && b.failed === 0)) {
    panel.classList.add('d-none');
    return;
  }
  panel.classList.remove('d-none');
  const running = batchRunning(b);
  const done = batchDone(b);
  const scanning = (b.scanDepth || 0) > 0;
  const staged = !b.started && !b.finished && !b.cancelled; // nothing was released for uploading
  const retrying = [...(b.inFlightItems || [])].filter((item) => item.retryScheduled);
  let label;
  if (scanning) {
    label = t('index.scanning_n', { n: b.scanSeen || 0, ready: b.scanReady || 0, skipped: b.scanSkipped || 0 });
  } else if (staged && b.pendingFiles.length) {
    // Make the explicit second step visible; invalid drops neither block valid images nor auto-submit.
    label = `${t('index.ready_n', { n: b.pendingFiles.length })} · ${t('index.start_indexing')}`;
  } else if (staged) label = t('index.failed_n', { n: b.failed }); // only invalid/skipped files were dropped
  else if (retrying.length) {
    const first = retrying[0];
    label = t('index.retrying_n_of_max_in', {
      n: first.retries || 1, max: MAX_503_RETRIES,
      seconds: Math.max(0, Math.ceil(((first.retryAt || Date.now()) - Date.now()) / 1000)),
      count: retrying.length,
    });
  } else if (running) {
    const anyUploading = [...(b.inFlightItems || [])].some((item) => item.phase === 'uploading' && !item.retryScheduled);
    label = t(anyUploading ? 'index.uploading' : 'index.embedding', { done, total: b.total });
  }
  else if (b.cancelled) label = t('index.cancelled', { ok: b.ok, failed: b.failed });
  else if (b.failed) label = t('index.done_partial', { ok: b.ok, failed: b.failed });
  else label = t('index.done_all', { n: b.ok });
  // Throttled speech: phase transitions + 25/50/75/90/100 milestones, never every percentage tick.
  if (scanning) announceSpeechOnce(`${b.caseId}:scanning`, t('index.scanning_n', { n: 0, ready: 0, skipped: 0 }));
  else if (staged && b.pendingFiles.length) announceSpeechOnce(`${b.caseId}:staged:${b.pendingFiles.length}`, label);
  else if (retrying.length) announceSpeechOnce(`${b.caseId}:retrying:${retrying[0].retries || 1}`, label);
  else if (running && b.total) {
    const pct = Math.round((done / b.total) * 100);
    const milestone = [25, 50, 75, 90, 100].filter((m) => pct >= m).at(-1) || 0;
    if (milestone) announceSpeechOnce(`${b.caseId}:milestone:${milestone}`, label);
  } else if (b.finished) announceSpeechOnce(`${b.caseId}:finished`, label);
  const progressPct = b.total ? Math.round((done / b.total) * 100) : 0;
  const uploadSent = b.uploadSent || 0;
  let uploadTransferred = uploadSent; // fully transferred images
  for (const item of b.inFlightItems || []) {
    if (item.uploadSentCounted) continue; // already included in uploadSent
    uploadTransferred += Math.min(1, Math.max(0, item.uploadProgress || 0)); // current attempt's partial progress
  }
  const uploadPct = b.total ? Math.round((uploadTransferred / b.total) * 100) : 0;
  const shownProgressPct = staged ? 0 : progressPct;
  const shownUploadPct = staged ? 0 : uploadPct;
  const shownDone = staged ? 0 : done;
  const shownUploadSent = staged ? 0 : uploadSent;

  setWidthIfChanged($('#upload-progress-bar'), shownProgressPct);
  setAttrIfChanged($('#upload-progress-bar'), 'aria-valuenow', String(shownProgressPct));
  setAttrIfChanged($('#upload-progress-bar'), 'aria-valuemin', '0');
  setAttrIfChanged($('#upload-progress-bar'), 'aria-valuemax', '100');
  setAttrIfChanged($('#upload-progress-bar'), 'aria-label', t('index.embedding_progress'));
  setAttrIfChanged($('#upload-progress-bar'), 'aria-valuetext', `${shownDone} / ${b.total}; ${b.failed || 0} failed`);
  setAttrIfChanged(panel, 'aria-busy', running || staged ? 'true' : 'false');
  setTextIfChanged($('#upload-progress-label'), label);
  setTextIfChanged($('#upload-loaded-count'), t('index.completed_n', { n: shownDone }));
  // Two independently accurate phases for the SAME per-image request:
  // XHR upload transfer vs. server-side embedding + vector insertion.
  setWidthIfChanged($('#upload-transfer-bar'), shownUploadPct);
  setAttrIfChanged($('#upload-transfer-bar'), 'aria-label', t('index.upload_transfer'));
  setAttrIfChanged($('#upload-transfer-bar'), 'aria-valuenow', String(shownUploadPct));
  setAttrIfChanged($('#upload-transfer-bar'), 'aria-valuemin', '0');
  setAttrIfChanged($('#upload-transfer-bar'), 'aria-valuemax', '100');
  setAttrIfChanged($('#upload-transfer-bar'), 'aria-valuetext', `${shownUploadSent} / ${b.total}`);
  setTextIfChanged($('#upload-transfer-count'), `${shownUploadSent} / ${b.total}`);
  const failedEl = $('#upload-failed-count');
  if (failedEl) {
    setClassIfChanged(failedEl, 'd-none', b.failed === 0);
    setTextIfChanged(failedEl, t('index.failed_n', { n: b.failed }));
  }
  const cancelBtn = $('#btn-cancel-batch');
  if (cancelBtn) {
    let cancelLabelKey = 'index.clear_status';
    if (scanning || running) cancelLabelKey = b.started ? 'index.stop_remaining' : 'index.clear_ready';
    else if (staged) cancelLabelKey = 'index.clear_ready';
    setTextIfChanged(cancelBtn, t(cancelLabelKey));
  }

  // Rebuild failed details only when their content/language/cap/overflow changes.
  const details = $('#upload-failed-details');
  if (details) {
    const failedList = b.failedList || [];
    const n = failedList.length + (b.failedOverflow || 0);
    setClassIfChanged(details, 'd-none', n === 0);
    const signature = n > 0 ? failedSignature(b) : '';
    if (n > 0) setTextIfChanged($('#upload-failed-summary'), t('index.failed_list_title', { n }));
    if (signature !== renderedFailedSignature) {
      renderedFailedSignature = signature;
      const ul = $('#upload-failed-list');
      if (ul) {
        ul.innerHTML = '';
        for (const it of failedList) {
          const li = document.createElement('li');
          const nameReason = document.createElement('span');
          nameReason.textContent = `${it.name} — ${it.reason}`; // verbatim server error + exact name
          li.appendChild(nameReason);
          const hint = failureExplanation(it.kind);
          if (hint) {
            const help = document.createElement('span');
            help.className = 'd-block text-muted-sentinel';
            help.textContent = `${it.kind || 'failed'} — ${hint}`;
            li.appendChild(help);
          }
          ul.appendChild(li);
        }
        if (b.failedOverflow > 0) {
          const li = document.createElement('li');
          li.className = 'text-muted-sentinel';
          li.textContent = t('index.and_more_n', { n: b.failedOverflow });
          ul.appendChild(li);
        }
      }
    }
  }
}

// The dock lists EVERY case with a batch. Stable per-case DOM is updated numerically in place;
// rows and their controls are created once, reordered/removed only when cases change.
const dockRows = new Map(); // caseId -> persistent element references

function createDockRow(caseId) {
  const row = document.createElement('div');
  row.className = 'dock-row';
  row.dataset.caseId = caseId;

  const top = document.createElement('div');
  top.className = 'd-flex justify-content-between align-items-center gap-2';
  const nameEl = document.createElement('span');
  nameEl.className = 'small text-truncate dock-name';
  const spinner = document.createElement('span');
  spinner.className = 'spinner-border spinner-border-sm dock-spin me-1';
  spinner.setAttribute('role', 'status');
  spinner.setAttribute('aria-hidden', 'true');
  spinner.classList.add('d-none');
  const nameText = document.createElement('span');
  nameText.className = 'dock-name-text';
  nameEl.appendChild(spinner);
  nameEl.appendChild(nameText);
  const right = document.createElement('span');
  right.className = 'small mono flex-shrink-0';
  const progressText = document.createElement('span');
  const failedSep = document.createElement('span');
  failedSep.textContent = ' · ';
  failedSep.classList.add('d-none');
  const failedText = document.createElement('span');
  failedText.className = 'text-danger';
  failedText.classList.add('d-none');
  right.appendChild(progressText);
  right.appendChild(failedSep);
  right.appendChild(failedText);
  top.appendChild(nameEl);
  top.appendChild(right);
  row.appendChild(top);

  const progressOuter = document.createElement('div');
  progressOuter.className = 'progress progress-thin mt-1';
  const bar = document.createElement('div');
  bar.className = 'progress-bar';
  bar.setAttribute('role', 'progressbar');
  bar.setAttribute('aria-valuemin', '0');
  bar.setAttribute('aria-valuemax', '100');
  bar.setAttribute('aria-valuenow', '0');
  bar.style.width = '0%';
  progressOuter.appendChild(bar);
  row.appendChild(progressOuter);

  const cancelBtn = document.createElement('button');
  cancelBtn.type = 'button';
  cancelBtn.className = 'btn btn-sm btn-outline-danger py-0 dock-cancel d-none';
  cancelBtn.textContent = '';
  cancelBtn.addEventListener('click', () => cancelBatch(caseId));
  row.appendChild(cancelBtn);

  return { caseId, row, nameEl, nameText, spinner, progressText, failedSep, failedText, bar, cancelBtn };
}

function embedderStatusName() {
  if (embedderHealth.embedder === 'down') return 'unavailable';
  const items = [...batches.values()].flatMap((b) => [...(b.inFlightItems || [])]);
  if (items.some((item) => item.retryScheduled && item.retryStatus === 503)) return 'busy';
  if (items.some((item) => item.retryScheduled && item.retryStatus === 502)) return 'unavailable';
  if (items.some((item) => item.retryScheduled)) return 'busy';
  if (embedderHealth.embedder === 'up') return 'ready';
  return 'unknown';
}
function renderDock() {
  const dock = $('#uploads-dock');
  const list = $('#uploads-dock-list');
  if (!dock || !list) return;
  const embedderStatus = $('#embedder-status');
  if (embedderStatus) {
    const name = embedderStatusName();
    setTextIfChanged(embedderStatus, t(`index.embedder_${name}`));
    embedderStatus.className = `small embedder-${name}`;
  }
  const entries = [...batches.values()].filter((b) => b.total > 0 || b.failed > 0 || (b.scanDepth || 0) > 0);
  if (!entries.length) {
    dock.classList.add('d-none');
    list.innerHTML = '';
    for (const rec of dockRows.values()) rec.row.remove?.();
    dockRows.clear();
    return;
  }
  dock.classList.remove('d-none');

  const wanted = new Set(entries.map((b) => b.caseId));
  for (const [key, rec] of dockRows) {
    if (!wanted.has(key)) {
      if (list.removeChild) {
        try { list.removeChild(rec.row); } catch { rec.row.remove?.(); }
      } else rec.row.remove?.();
      dockRows.delete(key);
    }
  }

  for (const b of entries) {
    let rec = dockRows.get(b.caseId);
    if (!rec) {
      rec = createDockRow(b.caseId);
      dockRows.set(b.caseId, rec);
    }
    const c = state.cases.find((x) => x.id === b.caseId);
    const name = c ? c.name : b.caseId.slice(0, 8);
    const running = batchRunning(b);
    const scanning = (b.scanDepth || 0) > 0;
    const staged = !b.started && !b.finished && !b.cancelled && b.total > 0;
    const stagedFailure = !b.started && !b.finished && !b.cancelled && b.failed > 0;
    const done = batchDone(b);
    let progressText = staged ? t('index.ready_n', { n: b.pendingFiles.length }) : `${done} / ${b.total}`;
    if (!b.total && stagedFailure) progressText = t('index.failed_n', { n: b.failed });
    if (scanning) {
      progressText = t('index.scanning_n', { n: b.scanSeen || 0, ready: b.scanReady || 0, skipped: b.scanSkipped || 0 });
    }
    const retryingItems = [...(b.inFlightItems || [])].filter((item) => item.retryScheduled);
    if (retryingItems.length) {
      const first = retryingItems[0];
      const seconds = Math.max(0, Math.ceil(((first.retryAt || Date.now()) - Date.now()) / 1000));
      progressText = t('index.retrying_n_of_max_in', {
        n: first.retries || 1, max: MAX_503_RETRIES, seconds, count: retryingItems.length,
      });
    }
    const progressPct = staged || !b.total ? 0 : Math.round((done / b.total) * 100);

    setTextIfChanged(rec.nameText, name);
    if (rec.nameEl.title !== name) rec.nameEl.title = name;
    setAttrIfChanged(rec.nameEl, 'title', name);
    setClassIfChanged(rec.spinner, 'd-none', !running);
    setTextIfChanged(rec.progressText, progressText);
    setClassIfChanged(rec.failedSep, 'd-none', !b.failed);
    setClassIfChanged(rec.failedText, 'd-none', !b.failed);
    setTextIfChanged(rec.failedText, b.failed ? t('index.failed_n', { n: b.failed }) : '');
    setWidthIfChanged(rec.bar, progressPct);
    setAttrIfChanged(rec.bar, 'aria-valuenow', String(progressPct));
    setAttrIfChanged(rec.bar, 'aria-valuetext', progressText + (b.failed ? `; ${b.failed} failed` : ''));
    setAttrIfChanged(rec.bar, 'aria-label', name);
    setClassIfChanged(rec.bar, 'progress-bar-animated', running);
    setClassIfChanged(rec.cancelBtn, 'd-none', !(running || staged || stagedFailure || scanning));
    setTextIfChanged(rec.cancelBtn, t(scanning || staged || stagedFailure ? 'index.clear_ready' : (b.started ? 'index.stop_remaining' : 'index.cancel')));
  }
  const wantedOrder = entries.map((b) => b.caseId);
  const currentOrder = Array.from(list.children || [])
    .map((row) => row.dataset?.caseId || '')
    .filter(Boolean);
  if (currentOrder.join('\n') !== wantedOrder.join('\n')) {
    for (const caseId of wantedOrder) list.appendChild(dockRows.get(caseId).row); // retained nodes; reorder only
  }
}

// Sidebar badge per case with a running batch — visible even when the dock is collapsed and
// regardless of which case is open.
function updateSidebarBadges() {
  for (const el of document.querySelectorAll('[data-upload-badge]')) {
    const b = batches.get(el.dataset.uploadBadge);
    const show = b && b.total > 0 && batchRunning(b);
    el.classList.toggle('d-none', !show);
    if (show) {
      const done = batchDone(b);
      el.textContent = `${done}/${b.total}`;
      el.title = t('index.progress', { done, total: b.total });
    }
  }
}

function cancelBatch(caseId) {
  const b = batches.get(caseId);
  if (!b) return;
  // Capture truthful terminal outcome before clearing queued/retrying/in-flight state.
  const cancelledRemaining = b.pendingFiles.length + (b.inFlight || 0);
  const scanIncomplete = (b.scanDepth || 0) > 0;
  const wasScanning = !b.started && scanIncomplete;
  const wasFinished = b.finished;
  const wasStaged = !b.started && !scanIncomplete && !wasFinished;
  b.cancelled = true; // in-flight uploads settle as no-ops via the batch-identity guards
  b.pendingFiles.length = 0;
  b.scanDepth = 0;
  b.scanToken = (b.scanToken || 0) + 1; // invalidate late directory reads + scan chunks
  b.scanSeen = 0;
  b.scanReady = 0;
  b.scanSkipped = 0;
  b.inFlightItems?.clear();
  for (const timer of b.retryTimers || []) { try { clearTimeout(timer); } catch { /* already settled */ } }
  b.retryTimers?.clear();
  b.inFlight = 0;
  clearTimeout(b.hideTimer);
  for (const xhr of b.xhrs) { try { xhr.abort(); } catch { /* already settled */ } } // ONLY this case's uploads
  b.xhrs.clear();
  batches.delete(caseId);
  paintAll();
  stopPollingIfIdle();
  if (wasFinished) return; // Clear status removes summary; no claim of undoing committed images
  if (wasStaged || wasScanning) {
    toast(t('index.clear_ready_done', { ready: b.total || 0, skipped: b.failed || 0 }), 'info');
    return;
  }
  // Stop remaining: committed images + failures + skipped entries aren't rolled back; in-flight
  // requests may have committed even if their responses haven't arrived. No cancelled image deletion.
  toast(t('index.cancelled_outcome', {
    remaining: cancelledRemaining, ok: b.ok || 0, failed: b.failed || 0,
    scanIncomplete: scanIncomplete ? 1 : 0,
  }), 'warning');
}

function retryFailed(caseId) {
  const b = batches.get(caseId);
  if (!b || b.cancelled || b.scanning || (b.scanDepth || 0) > 0) return false;
  if (b.started && !b.finished) return false; // don't inject a second copy while original items still run

  const sources = [...(b.retrySources || new Map()).values()];
  if (!sources.length) return false;
  // Retry scope is terminal retryable failed valid images only. Invalid/skipped + permanent 4xx aren't retried.
  const retryableKeys = new Set(sources.map(retrySourceKey));
  const log = b.failedLog || [];
  // Retry only `retryableKeys`; invalid + permanently rejected entries are not retryable.
  if (!retryableKeys.size) return false;

  for (const key of retryableKeys) {
    (b.retrySources ||= new Map()).delete(key);
  }
  if (log.length) {
    b.failedLog = log.filter((x) => !retryableKeys.has(x.retryKey));
    b.failed = Math.max(0, (b.failed || 0) - retryableKeys.size); // one original terminal outcome per retry key
  }
  rebuildFailedLists(b);

  const retryItems = sources.map((item) => ({
    ...item,
    retries: 0, retryAttempt: 0, retryScheduled: false, retryAt: null,
    retryAfter: null, retryReason: null, retryTimer: null, retrying: false,
    phase: 'queued', error: null, errorStatus: null,
    uploadProgress: 0, // retry re-sends; keep uploadSentCounted historical per-image count accurate
  }));
  // Items that previously sent bytes aren't counted again in uploadSent; retry progress reflects current attempt.
  b.finished = false;
  b.cancelled = false;
  b.started = true;
  b.pendingFiles.push(...retryItems);
  paintAll();
  startPolling();
  pumpUploads();
  return true;
}

$('#btn-start-indexing').addEventListener('click', startIndexing);
$('#btn-retry-failed')?.addEventListener('click', () => { if (state.currentCase) retryFailed(state.currentCase); });
$('#btn-clear-invalid')?.addEventListener('click', () => { if (state.currentCase) clearSkipped(state.currentCase); });
$('#btn-remove-failed')?.addEventListener('click', () => { if (state.currentCase) removeFailed(state.currentCase); });
$('#btn-download-failed-list')?.addEventListener('click', () => { if (state.currentCase) downloadFailedList(state.currentCase); });

$('#btn-cancel-batch').addEventListener('click', () => {
  if (state.currentCase) cancelBatch(state.currentCase);
});

// ---------------- search ------------------------------------------------------------------------

$('#search-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  await runSearch();
});

// Dedicated cross-case entry point: runs the same search pipeline, but explicitly aimed at the
// multi-case selection (sidebar checkboxes -> effectiveCaseIDs -> `cases=` fan-out to backend).
// Requires >= 2 cases in the effective set; otherwise fall back to the single-case flow.
$('#btn-search-multi').addEventListener('click', async () => {
  if (effectiveCaseIDs().length < 2) { toast(t('js.select_case_first'), 'error'); return; }
  await runSearch();
});

async function runSearch() {
  const caseIDs = effectiveCaseIDs();
  if (!caseIDs.length) { toast(t('js.select_case_first'), 'error'); return; }
  const q = $('#q-text').value.trim();
  const imgFile = $('#q-image').files[0];
  let k = parseInt($('#k-input').value, 10);
  if (Number.isNaN(k)) k = 50;
  k = Math.min(500, Math.max(1, k));
  if (!q && !imgFile) { toast(t('js.enter_query'), 'error'); return; }

  $('#search-status').textContent = t('js.searching');
  try {
    let data;
    const casesParam = caseIDs.length > 1 ? caseIDs.join(',') : '';
    if (imgFile) {
      const fd = new FormData();
      fd.append('file', imgFile);
      fd.append('k', String(k));
      fd.append('scope', 'all');
      if (casesParam) fd.append('cases', casesParam);
      data = await api(`/api/v1/cases/${caseIDs[0]}/search/image`, { method: 'POST', form: fd });
    } else {
      const params = new URLSearchParams({ q, k: String(k), scope: 'all' });
      if (casesParam) params.set('cases', casesParam);
      data = await api(`/api/v1/cases/${caseIDs[0]}/search/text?${params}`);
    }
    state.results = data.results || [];
    state.selected.clear();
    state.lastQuery = q;
    state.lastImageFile = imgFile;
    $('#cutoff-slider').value = 0;
    applyViewMode(state.viewMode, true);
    scheduleRenderResults();
    const shown = visibleResults().length;
    $('#search-status').textContent = imgFile ? t('js.results_for_image', { n: shown }) : t('js.results_for_text', { n: shown, q });
  } catch (err) {
    $('#search-status').textContent = '';
    toast(err.message, 'error');
  }
}

function applyViewMode(mode, resetSlider) {
  state.viewMode = mode;
  if (mode === 'top') {
    state.cutoff = parseFloat($('#cutoff-slider').value);
    $('#btn-download-cutoff').textContent = t('search.download_ge');
  } else {
    if (resetSlider) $('#cutoff-slider').value = -1;
    state.upperBound = parseFloat($('#cutoff-slider').value);
    $('#btn-download-cutoff').textContent = t('search.download_ge');
  }
}

$('#view-mode').addEventListener('change', (e) => { applyViewMode(e.target.value, true); scheduleRenderResults(); });
$('#k-input').addEventListener('input', () => { if (state.results.length) scheduleRenderResults(); });
$('#cutoff-slider').addEventListener('input', (e) => {
  const v = parseFloat(e.target.value);
  if (state.viewMode === 'top') state.cutoff = v; else state.upperBound = v;
  $('#cutoff-val').textContent = v.toFixed(2);
  scheduleRenderResults();
});

const RESULT_DOM_LIMIT = 500; // rendered cards are bounded; filtering happens before this limit

function resultLimit() {
  const input = $('#k-input');
  let k = parseInt(input ? input.value : '50', 10);
  if (Number.isNaN(k)) k = 50;
  return Math.min(RESULT_DOM_LIMIT, Math.max(1, k));
}

// Filter + order the ENTIRE retrieved case/case-set pool, then choose N. Only visibleResults()
// applies output N + the separate DOM/display cap; highest-scoring server top-k prefilter would
// make Bottom N / low cutoff review inspect only a subset of the cases. Cache by actual inputs.
// Bottom N orders matching scores ascending; visibleResults() keeps N. Moving its inclusion
// cutoff towards positive scores removes weak results and advances the next matching images.
let matchingCache = { source: null, viewMode: '', cutoff: null, upperBound: null, value: [] };
function matchingResults() {
  if (matchingCache.source === state.results && matchingCache.viewMode === state.viewMode
    && matchingCache.cutoff === state.cutoff && matchingCache.upperBound === state.upperBound) return matchingCache.value;

  let rs;
  if (state.viewMode === 'top') {
    // Highest N among results at/above the inclusion cutoff; score-descending.
    rs = [...state.results].sort((a, b) => b.score - a.score).filter((r) => r.score >= state.cutoff);
  } else {
    // Bottom N reviews borderline matching results: N lowest scores among results at/above
    // the inclusion cutoff, score-ascending. As the cutoff moves towards positive scores,
    // lower-scoring results drop out and the next matching images move into Bottom N.
    rs = [...state.results].sort((a, b) => a.score - b.score).filter((r) => r.score >= state.upperBound);
  }
  matchingCache = { source: state.results, viewMode: state.viewMode, cutoff: state.cutoff, upperBound: state.upperBound, value: rs };
  return rs;
}

function visibleResults() {
  return matchingResults().slice(0, resultLimit());
}

function clearResults() {
  state.results = [];
  $('#results-grid').innerHTML = '';
  $('#search-controls').classList.add('d-none');
  $('#search-status').textContent = '';
  const summary = $('#results-summary');
  if (summary) summary.textContent = '';
}

// displayName: what the user should see for an image — the original upload filename when
// known, else the stored name, else the id. Legacy rows (uploaded before original_name was
// persisted) have no recoverable original and keep showing the stored UUID-based name.
function displayName(meta, id) { return meta.original_name || meta.filename || id; }

function resultKey(r, rCase = r.case_id || state.currentCase) { return `${rCase}\n${r.id}`; }

function createResultCard(r, rCase, key) {
  const canDelete = state.role === 'owner' || state.role === 'editor';
  const card = document.createElement('div');
  card.className = 'card result-card';
  card.dataset.id = r.id;
  card.dataset.key = key;
  card.dataset.caseId = rCase;
  card.innerHTML = `
    <input type="checkbox" class="form-check-input select-check">
    <span class="score-pill mono"></span>
    ${canDelete ? '<button type="button" class="btn-remove-img"><span aria-hidden="true">✕</span></button>' : ''}
    <img class="thumb" loading="lazy" decoding="async">
    <div class="result-meta">
      <div class="small text-truncate"></div>
      <div class="label-caps"></div>
    </div>`;
  const img = card.querySelector('img.thumb');
  const thumbnail = `/api/v1/cases/${rCase}/images/${r.id}/thumbnail`;
  img.src = `${thumbnail}?w=320`;
  img.srcset = `${thumbnail}?w=320 320w, ${thumbnail}?w=640 640w`;
  img.sizes = '(max-width: 575px) calc(100vw - 48px), (max-width: 991px) 50vw, 180px';
  img.tabIndex = 0;
  img.setAttribute('role', 'button');
  img.addEventListener('error', () => { // stale vector without a DB row / file — local placeholder, not src=""
    img.style.objectFit = '';
    img.srcset = ''; img.sizes = ''; // otherwise srcset would override the local placeholder
    img.src = '/thumbnail-unavailable.svg';
    img.alt = t('js.image_unavailable');
    img.parentElement && card.classList.add('opacity-50');
  });
  const open = () => {
    const i = visibleResults().findIndex((x) => resultKey(x, x.case_id || state.currentCase) === key);
    if (i >= 0) openLightbox(i, rCase);
  };
  img.addEventListener('click', open);
  img.addEventListener('keydown', (e) => {
    if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); open(); }
  });
  card.querySelector('.select-check').addEventListener('change', (e) => {
    if (e.target.checked) state.selected.add(r.id); else state.selected.delete(r.id);
    card.classList.toggle('selected', e.target.checked); // only this checkbox + class; no grid rebuild
  });
  const rm = card.querySelector('.btn-remove-img');
  if (rm) rm.addEventListener('click', async (e) => {
    e.stopPropagation();
    const name = displayName(state.imageMeta.get(r.id) || {}, r.id);
    if (!confirm(t('js.remove_img_confirm', { name }))) return;
    try {
      await api(`/api/v1/cases/${rCase}/images/${r.id}`, { method: 'DELETE' });
      const key = resultKey(r, rCase);
      state.results = state.results.filter((x) => resultKey(x, x.case_id || state.currentCase) !== key);
      state.imageMeta.delete(r.id);
      state.selected.delete(r.id);
      toast(t('js.image_removed'));
      scheduleRenderResults();
    } catch (err) { toast(err.message, 'error'); }
  });
  return card;
}

function renderResults() {
  const grid = $('#results-grid');
  // matchingResults(): full pool → cutoff → global Top/Bottom N; renderResults(): keyed max500.
  const matching = matchingResults();
  const vis = matching.slice(0, resultLimit());
  if (state.results.length) $('#search-controls').classList.remove('d-none');
  $('#cutoff-val').textContent = parseFloat($('#cutoff-slider').value).toFixed(2);
  const summary = $('#results-summary');
  if (summary) summary.textContent = t('search.results_breakdown', {
    shown: vis.length, matching: matching.length, scanned: state.results.length,
  });

  const existing = new Map();
  for (const child of Array.from(grid.children)) {
    if (child.dataset.key) existing.set(child.dataset.key, child); else grid.removeChild(child);
  }
  const wanted = new Set();

  for (const r of vis) {
    const rCase = r.case_id || state.currentCase; // owning case — multi-case search results live in several
    const key = resultKey(r, rCase);
    wanted.add(key);
    let card = existing.get(key);
    if (!card) card = createResultCard(r, rCase, key); // retained cards never recreate/reload <img>
    const selected = state.selected.has(r.id);
    const meta = state.imageMeta.get(r.id) || {};
    const name = displayName(meta, r.id);
    const caption = r.caption || t('js.no_caption');
    card.querySelector('.score-pill').textContent = r.score.toFixed(3);
    const nameEl = card.querySelector('.result-meta .small');
    nameEl.textContent = name;
    nameEl.title = name;
    card.querySelector('.result-meta .label-caps').textContent = caption;
    const check = card.querySelector('.select-check');
    check.checked = selected;
    check.classList.toggle('checked', selected);
    check.title = t('js.select_image_name', { name });
    check.setAttribute('aria-label', t('js.select_image_name', { name }));
    card.classList.toggle('selected', selected);
    const img = card.querySelector('img.thumb');
    if (img && img.getAttribute('src') !== '/thumbnail-unavailable.svg') {
      img.alt = name;
      img.setAttribute('aria-label', t('js.open_image_name', { name }));
    } else if (img) img.alt = t('js.image_unavailable');
    const rm = card.querySelector('.btn-remove-img');
    if (rm) {
      rm.title = t('js.remove_img_title');
      rm.setAttribute('aria-label', t('js.remove_image_name', { name }));
    }
    grid.appendChild(card); // reorder retained DOM; appendChild moves rather than reloads images
  }

  // Reordered retained nodes were appended; remove anything no longer in the visible set.
  for (const child of Array.from(grid.children)) {
    if (child.dataset.key && !wanted.has(child.dataset.key)) grid.removeChild(child);
  }
}

let renderResultsQueued = false;
function scheduleRenderResults() { // coalesce slider input bursts into one frame
  if (renderResultsQueued) return;
  renderResultsQueued = true;
  const frame = globalThis.requestAnimationFrame || ((fn) => setTimeout(fn, 16));
  frame(() => { renderResultsQueued = false; renderResults(); });
}

// ---------------- downloads ------------------------------------------------------------------------

async function saveBlob(blob, filename) {
  const a = document.createElement('a');
  a.href = URL.createObjectURL(blob);
  a.download = filename;
  a.click();
  setTimeout(() => URL.revokeObjectURL(a.href), 5000);
}

async function downloadZip(ids, kind, caseID) {
  const cid = caseID || state.currentCase;
  if (!ids.length) { toast(t(`js.nothing_to_${kind}`), 'warning'); return; }
  try {
    const res = await fetch(`/api/v1/cases/${cid}/download`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': state.csrf },
      body: JSON.stringify({ image_ids: ids }),
    });
    if (!res.ok) {
      let d = {}; try { d = await res.json(); } catch {}
      throw new Error(d.error || `HTTP ${res.status}`);
    }
    const blob = await res.blob();
    saveBlob(blob, `sentinel-${cid.slice(0, 8)}-${Date.now()}.zip`);
    toast(t('js.exported_n', { n: ids.length }));
  } catch (err) { toast(err.message, 'error'); }
}

// Full-scan cutoff export — the backend re-runs the similarity search over the case's WHOLE
// image set (embedder fetch = full indexed count, capped at exportCap) and zips everything at
// or above the threshold. This is NOT the client-side filtered view (k <= 500), so the export
// covers the entire dataset, not just the displayed results. Bottom N changes which results
// fill N in the displayed review; cutoff downloads still include the full matching pool.
async function exportByCutoff() {
  const caseIDs = effectiveCaseIDs();
  if (!caseIDs.length) { toast(t('js.select_case_first'), 'error'); return; }
  if (!state.lastImageFile && !state.lastQuery.trim()) { toast(t('js.enter_query'), 'error'); return; }
  const cutoff = state.viewMode === 'top' ? state.cutoff : state.upperBound;
  const params = new URLSearchParams({ q: state.lastQuery, cutoff: String(cutoff), ge: '1' });
  if (caseIDs.length > 1) params.set('cases', caseIDs.join(','));
  const primary = caseIDs[0];
  try {
    const res = state.lastImageFile
      ? await fetch(`/api/v1/cases/${primary}/export/image?${params.toString()}`, {
          method: 'POST',
          headers: { 'X-CSRF-Token': state.csrf },
          body: (() => { const fd = new FormData(); fd.append('file', state.lastImageFile); return fd; })(),
        })
      : await fetch(`/api/v1/cases/${primary}/export/text?${params.toString()}`);
    if (!res.ok) {
      let d = {}; try { d = await res.json(); } catch {}
      throw new Error(d.error || `HTTP ${res.status}`);
    }
    const blob = await res.blob();
    saveBlob(blob, `sentinel-${primary.slice(0, 8)}-${Date.now()}.zip`);
    toast(t('js.exported_n', { n: parseInt(res.headers.get('X-Export-Count') || '0', 10) || 0 }));
  } catch (err) { toast(err.message, 'error'); }
}

$('#btn-download-cutoff').addEventListener('click', () => exportByCutoff());

$('#btn-download-selected').addEventListener('click', async () => {
  const byCase = new Map();
  for (const r of state.results) {
    if (!state.selected.has(r.id)) continue;
    const cid = r.case_id || state.currentCase;
    if (!byCase.has(cid)) byCase.set(cid, []);
    byCase.get(cid).push(r.id);
  }
  for (const [cid, ids] of byCase) await downloadZip(ids, 'download', cid);
});

// ---------------- lightbox ---------------------------------------------------------------------------

let lightboxReturnFocus = null;
function closeLightbox() {
  const lb = $('#lightbox');
  if (!lb?.classList.contains('open')) return;
  lb.classList.remove('open');
  lightboxReturnFocus?.focus?.();
  lightboxReturnFocus = null;
}
function openLightbox(i, caseID) {
  const vis = visibleResults();
  if (i < 0 || i >= vis.length) return;
  lightboxReturnFocus = document.activeElement || null;
  state.lbIndex = i;
  paintLightbox(vis[i], caseID);
  $('#lightbox').classList.add('open');
  $('#lb-close')?.focus?.();
}

function paintLightbox(r, caseID) {
  const cid = caseID || r.case_id || state.currentCase;
  const meta = state.imageMeta.get(r.id) || {};
  const name = displayName(meta, r.id);
  $('#lb-img').src = `/api/v1/cases/${cid}/images/${r.id}/file`;
  $('#lb-img').alt = name;
  $('#lb-filename').textContent = name;
  $('#lb-score').textContent = t('js.lb_score', { s: r.score.toFixed(3) });
  $('#lb-caption').textContent = r.caption || '';
}

// Save the current lightbox image under its original filename. A blob download is used on
// purpose — right-clicking the <img> would save it with the stored UUID-based name, which
// cannot be joined back to forensic reports.
$('#btn-lb-save').addEventListener('click', async () => {
  const vis = visibleResults();
  const r = vis[state.lbIndex];
  if (!r) return;
  const rCase = r.case_id || state.currentCase;
  const meta = state.imageMeta.get(r.id) || {};
  try {
    const res = await fetch(`/api/v1/cases/${rCase}/images/${r.id}/file`);
    if (!res.ok) throw new Error(`HTTP ${res.status}`);
    const blob = await res.blob();
    const a = document.createElement('a');
    a.href = URL.createObjectURL(blob);
    a.download = displayName(meta, r.id);
    a.click();
    setTimeout(() => URL.revokeObjectURL(a.href), 5000);
    toast(t('js.image_saved'));
  } catch (err) { toast(err.message, 'error'); }
});

function lbStep(delta) {
  const vis = visibleResults();
  if (!vis.length) return;
  state.lbIndex = (state.lbIndex + delta + vis.length) % vis.length;
  const r = vis[state.lbIndex];
  paintLightbox(r, r.case_id || state.currentCase);
}

$('#lb-close').addEventListener('click', closeLightbox);
$('#lb-prev').addEventListener('click', () => lbStep(-1));
$('#lb-next').addEventListener('click', () => lbStep(1));
$('#lightbox').addEventListener('click', (e) => { if (e.target === e.currentTarget) closeLightbox(); });
document.addEventListener('keydown', (e) => { // optional shortcuts; don't conflict with lightbox / existing arrows
  if ($('#lightbox').classList.contains('open')) return;
  if ((e.ctrlKey || e.metaKey) && e.key === 'Enter') {
    const btn = $('#btn-start-indexing');
    if (btn && !btn.disabled) { e.preventDefault(); startIndexing(); }
    return;
  }
  if (e.key === 'Escape' && state.currentCase) {
    const b = batches.get(state.currentCase);
    if (!b) return;
    e.preventDefault();
    if (b.started && !b.finished && !b.cancelled) {
      if (confirm(t('index.confirm_cancel_running'))) cancelBatch(state.currentCase);
    } else if (!b.started && !b.finished && !b.cancelled) cancelBatch(state.currentCase); // clear staged + scanning
  }
});
document.addEventListener('keydown', (e) => {
  if (!$('#lightbox').classList.contains('open')) return;
  if (e.key === 'Escape') { e.preventDefault(); closeLightbox(); return; }
  if (e.key === 'ArrowLeft') lbStep(-1);
  if (e.key === 'ArrowRight') lbStep(1);
  if (e.key === 'Tab') { // simple focus trap inside lightbox
    const root = $('#lightbox');
    const focusable = Array.from(root.querySelectorAll('button, [href], input, select, textarea, [tabindex]:not([tabindex="-1"])')).filter((x) => !x.disabled);
    if (!focusable.length) return;
    const first = focusable[0]; const last = focusable.at(-1);
    if (e.shiftKey && document.activeElement === first) { e.preventDefault(); last.focus(); }
    else if (!e.shiftKey && document.activeElement === last) { e.preventDefault(); first.focus(); }
  }
});

// ---------------- sharing (owner) ------------------------------------------------------------------------

const shareModal = () => bootstrap.Modal.getOrCreateInstance($('#share-modal'));
const adminModal = () => bootstrap.Modal.getOrCreateInstance($('#admin-modal'));

$('#btn-share').addEventListener('click', async () => {
  await refreshShareData();
  shareModal().show();
});

async function myGroups() { return (await api('/api/v1/groups')).groups; }

async function refreshShareData() {
  const caseId = state.currentCase;
  const [access, groups] = await Promise.all([
    api(`/api/v1/cases/${caseId}/access`),
    myGroups(),
  ]);

  // grant form: group dropdown
  const sel = $('#grant-group');
  sel.innerHTML = '<option value="">— none —</option>' +
    groups.map((g) => `<option value="${g.id}">${escapeHtml(g.name)}</option>`).join('');

  // individual members
  const ml = $('#member-list');
  ml.innerHTML = access.members.length ? '' : `<li class="list-group-item small text-muted-sentinel">${t('share.no_individual')}</li>`;
  for (const m of access.members) {
    const li = document.createElement('li');
    li.className = 'list-group-item d-flex justify-content-between align-items-center';
    li.innerHTML = `<span>${escapeHtml(m.name)} <span class="mono text-muted-sentinel small">${m.user_id}</span> ${roleBadge(m.role)}</span>`;
    const btn = document.createElement('button');
    btn.className = 'btn btn-sm btn-outline-danger';
    btn.textContent = t('share.revoke');
    btn.addEventListener('click', async () => {
      try { await api(`/api/v1/cases/${caseId}/access?user_id=${m.user_id}`, { method: 'DELETE' }); toast(t('js.access_revoked')); refreshShareData(); }
      catch (err) { toast(err.message, 'error'); }
    });
    li.appendChild(btn);
    ml.appendChild(li);
  }

  // group shares
  const sl = $('#share-list');
  sl.innerHTML = access.group_shares.length ? '' : `<li class="list-group-item small text-muted-sentinel">${t('share.no_groups')}</li>`;
  for (const s of access.group_shares) {
    const li = document.createElement('li');
    li.className = 'list-group-item d-flex justify-content-between align-items-center';
    li.innerHTML = `<span>${escapeHtml(s.name)} ${roleBadge(s.role)}</span>`;
    const btn = document.createElement('button');
    btn.className = 'btn btn-sm btn-outline-danger';
    btn.textContent = t('share.revoke');
    btn.addEventListener('click', async () => {
      try { await api(`/api/v1/cases/${caseId}/access?group_id=${s.group_id}`, { method: 'DELETE' }); toast(t('js.share_revoked')); refreshShareData(); }
      catch (err) { toast(err.message, 'error'); }
    });
    li.appendChild(btn);
    sl.appendChild(li);
  }

  // my groups + membership management
  const gl = $('#group-list');
  gl.innerHTML = '';
  for (const g of groups) {
    const li = document.createElement('li');
    li.className = 'list-group-item';
    const isOwner = g.owner_id === state.user.id;
    li.innerHTML = `<div class="fw-semibold">${escapeHtml(g.name)} ${isOwner ? `<span class="label-caps">${t('role.owner')}</span>` : ''}</div>`;
    if (g.members && g.members.length) {
      const ul = document.createElement('ul');
      ul.className = 'list-unstyled small mb-0';
      for (const m of g.members) {
        const row = document.createElement('li');
        row.innerHTML = `<span>${escapeHtml(m.name)} <span class="mono text-muted-sentinel">${m.id}</span></span>`;
        if (isOwner && m.id !== state.user.id) {
          const x = document.createElement('button');
          x.className = 'btn btn-sm btn-link p-0 ms-2';
          x.textContent = '×';
          x.title = t('js.remove_from_group_title');
          x.addEventListener('click', async () => {
            try { await api(`/api/v1/groups/${g.id}/members/${m.id}`, { method: 'DELETE' }); toast(t('js.member_removed', { name: m.name })); refreshShareData(); }
            catch (err) { toast(err.message, 'error'); }
          });
          row.appendChild(x);
        }
        ul.appendChild(row);
      }
      li.appendChild(ul);
    }
    gl.appendChild(li);
  }
}

$('#grant-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const user_id = $('#grant-user').value.trim();
  const group_id = $('#grant-group').value;
  if (!!user_id === !!group_id) { toast(t('js.grant_one_target'), 'error'); return; }
  try {
    await api(`/api/v1/cases/${state.currentCase}/access`, {
      method: 'POST',
      body: { user_id, group_id, role: $('#grant-role').value },
    });
    toast(t('js.access_granted'));
    $('#grant-user').value = '';
    refreshShareData();
  } catch (err) { toast(err.message, 'error'); }
});

$('#group-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const name = $('#new-group-name').value.trim();
  if (!name) return;
  try {
    await api('/api/v1/groups', { method: 'POST', body: { name } });
    toast(t('js.group_created', { name }));
    $('#new-group-name').value = '';
    refreshShareData();
  } catch (err) { toast(err.message, 'error'); }
});

// ---------------- admin: officer provisioning ---------------------------------------------------------------

function fmtBytes(n) {
  if (n < 1024) return `${n} B`;
  const units = ['KiB', 'MiB', 'GiB', 'TiB'];
  let v = n, i = -1;
  do { v /= 1024; i++; } while (v >= 1024 && i < units.length - 1);
  return `${v.toFixed(1)} ${units[i]}`;
}

function renderAdminStats(m) {
  $('#stat-users').textContent = `${m.users.total} (${m.users.admins})`;
  $('#stat-cases').textContent = m.cases_total;
  $('#stat-images').textContent = m.images_indexed;
  $('#stat-disk').textContent = fmtBytes(m.storage_bytes);
}

async function deleteUser(u) {
  if (!confirm(t('js.delete_user_confirm', { name: u.name, id: u.id, cases: u.cases, images: u.images }))) return;
  try {
    await api(`/api/v1/users/${u.id}`, { method: 'DELETE' });
    toast(t('js.user_deleted', { name: u.name }));
    $('#btn-admin').click(); // refresh list + stats
  } catch (err) { toast(err.message, 'error'); }
}

$('#btn-admin').addEventListener('click', async () => {
  let users = [];
  try {
    const [userData, metrics] = await Promise.all([api('/api/v1/users'), api('/api/v1/admin/metrics')]);
    users = userData.users;
    renderAdminStats(metrics);
  } catch (err) { toast(err.message, 'error'); }
  const ul = $('#user-list');
  ul.innerHTML = '';
  for (const u of users) {
    const li = document.createElement('li');
    li.className = 'list-group-item d-flex justify-content-between align-items-center';
    li.innerHTML = `<span class="text-truncate">${escapeHtml(u.name)} <span class="mono text-muted-sentinel small">${u.id}</span>
        ${u.is_admin ? '<span class="badge badge-role-owner ms-1">admin</span>' : ''}
        <span class="text-muted-sentinel small mono ms-2">${t('admin.owns', { cases: u.cases, images: u.images })}</span></span>`;
    const btn = document.createElement('button');
    btn.className = 'btn btn-sm btn-outline-danger flex-shrink-0';
    btn.textContent = t('admin.delete_btn');
    btn.addEventListener('click', () => deleteUser(u));
    li.appendChild(btn);
    ul.appendChild(li);
  }
  adminModal().show();
});

$('#user-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const pw = $('#new-user-pass').value;
  if (pw.length < 8) { toast(t('admin.password_min8'), 'error'); return; }
  if (pw !== $('#new-user-pass2').value) { toast(t('auth.passwords_mismatch'), 'error'); return; }
  try {
    await api('/api/v1/users', {
      method: 'POST',
      body: {
        officer_id: $('#new-user-id').value.trim(),
        name: $('#new-user-name').value.trim(),
        password: pw,
      },
    });
    toast(t('js.officer_created'));
    e.target.reset();
    $('#btn-admin').click(); // refresh list
  } catch (err) { toast(err.message, 'error'); }
});

// ---------------- API tokens (external pipelines) -------------------------------------------------

const tokensModal = () => bootstrap.Modal.getOrCreateInstance($('#tokens-modal'));

async function loadTokens() {
  const data = await api('/api/v1/tokens');
  const ul = $('#token-list');
  ul.innerHTML = '';
  for (const tk of data.tokens) {
    const li = document.createElement('li');
    li.className = 'list-group-item d-flex justify-content-between align-items-center';
    li.innerHTML = `<span>${escapeHtml(tk.name)} <span class="mono text-muted-sentinel small">${tk.created_at.slice(0, 10)}</span></span>`;
    const btn = document.createElement('button');
    btn.className = 'btn btn-sm btn-outline-danger ms-2';
    btn.textContent = t('share.revoke');
    btn.addEventListener('click', async () => {
      try { await api(`/api/v1/tokens/${tk.id}`, { method: 'DELETE' }); toast(t('js.token_revoked', { name: tk.name })); loadTokens(); }
      catch (err) { toast(err.message, 'error'); }
    });
    li.appendChild(btn);
    ul.appendChild(li);
  }
}

$('#btn-tokens').addEventListener('click', async () => {
  $('#token-reveal').classList.add('d-none');
  try { await loadTokens(); } catch (err) { toast(err.message, 'error'); }
  tokensModal().show();
});

$('#token-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const name = $('#new-token-name').value.trim();
  if (!name) return;
  try {
    const data = await api('/api/v1/tokens', { method: 'POST', body: { name } });
    $('#token-reveal-value').value = data.token;
    $('#token-reveal').classList.remove('d-none');
    e.target.reset();
    loadTokens();
  } catch (err) { toast(err.message, 'error'); }
});

$('#btn-copy-token').addEventListener('click', async () => {
  const val = $('#token-reveal-value').value;
  try { await navigator.clipboard.writeText(val); toast(t('js.token_copied')); }
  catch { $('#token-reveal-value').select(); document.execCommand('copy'); toast(t('js.token_selected'), 'warning'); }
});

// ---------------- docs view ---------------------------------------------------------------------

$('#btn-docs').addEventListener('click', () => {
  $('#view-app').classList.add('d-none');
  $('#view-docs').classList.remove('d-none');
});

$('#btn-docs-back').addEventListener('click', () => {
  $('#view-docs').classList.add('d-none');
  $('#view-app').classList.remove('d-none');
});

// ---------------- theme toggle -------------------------------------------------------------

function initThemeToggle() {
  const btn = $('#theme-toggle');
  if (!btn) return;
  btn.addEventListener('click', () => {
    const next = document.documentElement.dataset.theme === 'dark' ? 'light' : 'dark';
    document.documentElement.dataset.theme = next;
    localStorage.setItem('sentinel-theme', next);
    btn.setAttribute('aria-label', t(next === 'dark' ? 'theme.to_light' : 'theme.to_dark'));
  });
}

// ---------------- go ---------------------------------------------------------------------------------

document.addEventListener('DOMContentLoaded', boot);
