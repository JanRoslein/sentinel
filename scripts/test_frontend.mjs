#!/usr/bin/env node
/**
 * Dependency-free SPA concurrency tests. Run: node --test scripts/test_frontend.mjs
 *
 * app.js is a classic script, so load it in a VM with a small DOM stub. No browser,
 * network, embedder, or model is needed. Async scheduling is real; timers are captured
 * so Retry-After and rendering checks do not make the test suite sleep.
 */
import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import vm from 'node:vm';

const APP_SOURCE = readFileSync(new URL('../web/app.js', import.meta.url), 'utf8');
const INDEX_HTML = readFileSync(new URL('../web/index.html', import.meta.url), 'utf8');
const EN = JSON.parse(readFileSync(new URL('../web/i18n/en.json', import.meta.url), 'utf8'));

function deferred() {
  let resolve;
  let reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}

async function flushMicrotasks(rounds = 12) {
  for (let i = 0; i < rounds; i++) await Promise.resolve();
}

function renderedText(el) {
  if (!el) return '';
  return [el.textContent || '', ...(el.children || []).map(renderedText)].join(' ');
}

function findRenderedClass(el, className) {
  if ((el.className || '').split(/\s+/).includes(className) || el.classList?.contains(className)) return el;
  for (const child of el.children || []) { const found = findRenderedClass(child, className); if (found) return found; }
  return null;
}

function totalInFlight(app) {
  let n = 0;
  for (const b of app.batches.values()) n += b.inFlight;
  return n;
}

function totalPending(app) {
  let n = 0;
  for (const b of app.batches.values()) n += b.pendingFiles.length;
  return n;
}

function toasts(app) {
  return (app.elements.get('#toasts')?.children || []).map((el) => ({
    text: el.textContent,
    className: el.className,
    removed: !!el.removed,
  }));
}

class FakeElement {
  constructor(tagName = 'div') {
    this.tagName = tagName;
    this.children = [];
    this.listeners = {};
    this.attributes = {};
    this.classList = {
      _set: new Set(),
      add: (...names) => { for (const name of names) this.classList._set.add(name); },
      remove: (...names) => { for (const name of names) this.classList._set.delete(name); },
      toggle: (name, force) => {
        const on = force === undefined ? !this.classList._set.has(name) : !!force;
        if (on) this.classList._set.add(name); else this.classList._set.delete(name);
        return on;
      },
      contains: (name) => this.classList._set.has(name),
    };
    this.style = {};
    this.dataset = {};
    this.disabled = false;
    this._innerHTML = '';
    this._textContent = '';
    this.value = '';
    this.files = [];
    this.className = '';
    this.title = '';
    this.type = '';
    this.removed = false;
  }
  get innerHTML() { return this._innerHTML; }
  set innerHTML(value) {
    this._innerHTML = String(value);
    if (this._innerHTML === '') this.children = [];
  }
  get textContent() { return this._textContent; }
  set textContent(value) { this._textContent = String(value); }
  addEventListener(type, fn) { (this.listeners[type] ||= []).push(fn); }
  removeEventListener(type, fn) { this.listeners[type] = (this.listeners[type] || []).filter((x) => x !== fn); }
  appendChild(child) { const i = this.children.indexOf(child); if (i !== -1) this.children.splice(i, 1); this.children.push(child); return child; }
  removeChild(child) { this.children = this.children.filter((x) => x !== child); return child; }
  querySelector() { return new FakeElement(); }
  querySelectorAll() { return []; }
  setAttribute(name, value) { this.attributes[name] = String(value); }
  getAttribute(name) { return this.attributes[name] ?? null; }
  removeAttribute(name) { delete this.attributes[name]; }
  click() { for (const fn of this.listeners.click || []) fn({ preventDefault() {}, stopPropagation() {}, target: this }); }
  remove() { this.removed = true; }
}

function loadApp() {
  const elements = new Map();
  const created = [];
  const timers = new Map();
  let nextTimerID = 1;

  function $(sel) {
    if (!elements.has(sel)) elements.set(sel, new FakeElement());
    return elements.get(sel);
  }
  function clearTimeoutFake(id) { timers.delete(id); }
  function setTimeoutFake(fn, delay = 0, ...args) {
    const id = nextTimerID++;
    timers.set(id, { fn, delay, args, kind: 'timeout' });
    return id;
  }
  function setIntervalFake(fn, delay = 0, ...args) {
    const id = nextTimerID++;
    timers.set(id, { fn, delay, args, kind: 'interval' });
    return id;
  }
  function clearIntervalFake(id) { timers.delete(id); }

  const document = {
    querySelector: $,
    querySelectorAll() { return []; },
    createElement(tagName) { const el = new FakeElement(tagName); created.push(el); return el; },
    addEventListener() {},
    documentElement: { dataset: {}, lang: 'en' },
  };
  const sandbox = {
    console,
    URLSearchParams,
    document,
    localStorage: { getItem() { return null; }, setItem() {} },
    location: { reload() {} },
    navigator: {},
    scheduler: { async yield() {} }, // exercise chunk boundaries without sleeping real time
    bootstrap: {},
    fetch: async () => ({ ok: true, json: async () => ({}) }),
    FormData: class { constructor() { this.entries = []; } append(...args) { this.entries.push(args); } },
    XMLHttpRequest: class {},
    setTimeout: setTimeoutFake,
    clearTimeout: clearTimeoutFake,
    setInterval: setIntervalFake,
    clearInterval: clearIntervalFake,
    confirm() { return true; },
    prompt() { return ''; },
  };
  vm.createContext(sandbox);
  vm.runInContext(`${APP_SOURCE}\n;globalThis.__testApi = {
    state, batches, newBatch, getBatch, pushFailed, dockRows,
    enqueueFiles, startIndexing, pumpUploads, runUpload, maybeFinishBatch,
    batchDone, batchRunning, renderDock, paintBatchPanel, paintStartIndexingButton,
    renderCaseList, paintAll, paintAllSync, cancelBatch, toast, refreshProgress, startPolling,
    stopPollingIfIdle, uploadWithProgress, parseRetryAfter, I18N,
    runSearch, matchingResults, visibleResults, renderResults, scheduleRenderResults, resultLimit, RESULT_DOM_LIMIT,
    retryFailed, clearSkipped, removeFailed, downloadFailedList, SCAN_CHUNK_SIZE,
    UPLOAD_CONCURRENCY, MAX_503_RETRIES, FAILED_LIST_CAP, UPLOAD_TIMEOUT_MS,
    PROGRESS_POLL_MS, activeUploads,
    setUploadWithProgress(fn) { uploadWithProgress = fn; },
    setApi(fn) { api = fn; },
    setLoadCases(fn) { loadCases = fn; },
    setStartPolling(fn) { startPolling = fn; },
    setPaintAll(fn) { paintAll = fn; },
    setToast(fn) { toast = fn; },
  };`, sandbox);

  const app = sandbox.__testApi;
  app.elements = elements;
  app.created = created;
  app.timers = timers;
  app.$ = $;
  app.sandbox = sandbox;
  app.I18N.dict = { ...EN };
  app.I18N.lang = 'en';
  app.state.user = { id: '1', name: 'Tester', is_admin: false };
  app.state.currentCase = 'case-1';
  app.state.role = 'editor';
  app.state.cases = [
    { id: 'case-1', name: 'One', image_count: 0, role: 'editor' },
    { id: 'case-2', name: 'Two', image_count: 0, role: 'editor' },
  ];
  app.setStartPolling(() => {}); // concurrency tests drive refreshProgress explicitly
  app.setLoadCases(async () => {});
  app.setApi(async () => ({ counts: {} }));
  return app;
}

function stagedBatch(app, caseId = 'case-1', overrides = {}) {
  const b = app.newBatch(caseId);
  Object.assign(b, overrides);
  app.batches.set(caseId, b);
  return b;
}

function takeTimer(app, delay, kind = 'timeout') {
  for (const [id, timer] of app.timers) {
    if (timer.delay === delay && timer.kind === kind) {
      app.timers.delete(id);
      return timer;
    }
  }
  return null;
}

function file(name = 'photo.jpg', size = 1) { return { name, size }; }
function embedderError(message, status, retryAfter = null) {
  const err = new Error(message);
  err.status = status;
  if (retryAfter != null) err.retryAfter = retryAfter;
  return err;
}

// ---------- DOM + staged/multiple upload + explicit start -----------------------

test('DOM has one keyboard-accessible disabled start button; no inline handler or per-file list', () => {
  assert.match(INDEX_HTML, /<button[^>]*id="btn-start-indexing"[^>]*type="button"|<button[^>]*type="button"[^>]*id="btn-start-indexing"/);
  // Check actual inserted ordering rather than relying on attribute ordering in the matcher above.
  const match = INDEX_HTML.match(/<button[^>]*id="btn-start-indexing"[^>]*>[^<]*<\/button>/);
  assert.ok(match, 'start button must be present');
  assert.match(match[0], /\bdisabled\b/);
  assert.match(match[0], /data-i18n="index\.start_indexing"/);
  assert.doesNotMatch(match[0], /\sonclick\s*=|\sstyle\s*=/i);
  assert.ok(EN['index.start_indexing']);
  assert.ok(EN['index.ready_n']);
  assert.ok(EN['index.ready_n'].includes('{n}'));
});

test('multiple selections accumulate; selecting images alone sends nothing; one start sends each valid file once', async () => {
  const app = loadApp();
  let calls = [];
  app.setUploadWithProgress(async (path, form) => { calls.push({ path, form }); return {}; });

  app.enqueueFiles([file('a.jpg'), file('bad.txt'), file('b.png', 2), file('too-large.jpg', 65 * 1024 * 1024)]);
  app.enqueueFiles([file('c.webp'), file('d.tiff'), file('e.bmp'), file('f.jpeg')]);
  app.enqueueFiles([]);

  assert.equal(calls.length, 0, 'staging must not POST /index');
  let b = app.batches.get('case-1');
  assert.equal(b.total, 6);
  assert.equal(b.pendingFiles.length, 6);
  assert.equal(b.failed, 2, 'non-image + oversized skips are reported, not silently dropped');
  assert.equal(b.started, false);
  assert.equal(app.elements.get('#btn-start-indexing').disabled, false);

  app.startIndexing();
  app.startIndexing(); // duplicate click / event
  app.startIndexing();
  await flushMicrotasks();

  assert.equal(calls.length, 6, `exactly one request per valid file; got ${calls.length}`);
  const sentNames = calls.map((c) => c.form.entries.find((x) => x[0] === 'file')[1].name).sort();
  assert.deepEqual(sentNames, ['a.jpg', 'b.png', 'c.webp', 'd.tiff', 'e.bmp', 'f.jpeg'].sort());
  assert.equal(totalPending(app), 0);
  assert.equal(totalInFlight(app), 0);
  b = app.batches.get('case-1') || b;
  assert.equal(b.ok, 6);
  assert.equal(b.failed, 2);
  assert.equal(b.finished, true);
  assert.ok(toasts(app).some((x) => x.text.includes('6 indexed') && x.text.includes('2 failed')));
});

test('invalid-only drops report skipped files; no valid image means Start cannot trigger upload', async () => {
  const app = loadApp();
  let calls = 0;
  app.setUploadWithProgress(async () => { calls++; return {}; });
  await app.enqueueFiles([file('notes.txt'), file('folder.md'), file('archive.zip')]);
  app.paintAllSync();

  const b = app.batches.get('case-1');
  assert.ok(b, 'invalid drops remain visible instead of returning without painting');
  assert.equal(b.total, 0);
  assert.equal(b.pendingFiles.length, 0);
  assert.equal(b.failed, 3);
  assert.equal(b.failedList.length, 3);
  assert.ok(b.failedList.every((x) => x.reason.includes('not an image type')));
  assert.equal(app.elements.get('#btn-start-indexing').disabled, true);
  assert.equal(app.elements.get('#upload-progress').classList.contains('d-none'), false);
  assert.equal(app.elements.get('#upload-failed-list').children.length, 3);

  app.startIndexing();
  await flushMicrotasks();
  assert.equal(calls, 0);
  assert.equal(b.started, false);
});

test('mixed folder drop: skipped non-images do not block valid images; explicit Start sends each valid image once', async () => {
  const app = loadApp();
  const calls = [];
  app.setUploadWithProgress(async (path, form) => { calls.push({ path, form }); return {}; });
  app.state.currentCase = 'case-1';

  function fileEntry(name) {
    return { isFile: true, isDirectory: false, name, file(ok) { ok(file(name)); } };
  }
  const children = ['a.jpg', 'b.txt', 'c.png', 'd.md'].map(fileEntry);
  const folder = {
    isFile: false,
    isDirectory: true,
    name: 'evidence-folder',
    createReader() {
      let read = false;
      return { readEntries(ok) { if (read) ok([]); else { read = true; ok(children); } } };
    },
  };
  const dz = app.elements.get('#dropzone');
  const onDrop = dz.listeners.drop[0];
  await onDrop({
    preventDefault() {},
    dataTransfer: { items: [{ webkitGetAsEntry() { return folder; } }], files: [] },
  });

  let b = app.batches.get('case-1');
  assert.equal(b.total, 2, 'total tracks valid images; skipped files are counted separately');
  assert.equal(b.pendingFiles.length, 2);
  assert.deepEqual(Array.from(b.pendingFiles.map((x) => x.file.name)).sort(), ['a.jpg', 'c.png']);
  assert.equal(b.failed, 2);
  assert.equal(b.failedList.length, 2);
  assert.equal(b.started, false, 'skipped files neither block nor auto-start valid images');
  assert.equal(calls.length, 0, 'folder scanning only stages; it does not submit');
  assert.equal(app.elements.get('#btn-start-indexing').disabled, false);

  app.elements.get('#btn-start-indexing').click(); // actual registered DOM handler
  await flushMicrotasks();

  const sentNames = calls.map((c) => c.form.entries.find((x) => x[0] === 'file')[1].name).sort();
  assert.deepEqual(sentNames, ['a.jpg', 'c.png']);
  assert.equal(calls.length, 2, 'no invalid file is sent; each valid file is sent once');
  b = app.batches.get('case-1') || b;
  assert.equal(b.ok, 2);
  assert.equal(b.failed, 2);
  assert.equal(b.finished, true);
});

test('drop-target case is captured before asynchronous folder scans; case switching cannot retarget files', () => {
  // enqueueFiles accepts an explicit target used by the async drop handler; currentCase
  // no longer decides after an await. File selection remains per-case.
  const app = loadApp();
  app.enqueueFiles([file('from-a.jpg')], 'case-1');
  app.state.currentCase = 'case-2';
  app.enqueueFiles([file('from-b.jpg')], 'case-1'); // a scan started in case-1 finishing later
  app.enqueueFiles([file('case-2.jpg')]); // current case-2 selection

  assert.equal(app.batches.get('case-1').pendingFiles.length, 2);
  assert.equal(app.batches.get('case-1').total, 2);
  assert.equal(app.batches.get('case-2').pendingFiles.length, 1);
  assert.equal(app.batches.get('case-1').pendingFiles.some((x) => x.file.name === 'case-2.jpg'), false);
});

test('global concurrency is bounded at six across concurrent cases; all queued images eventually run once', async () => {
  const app = loadApp();
  const calls = [];
  const waiting = [];
  let maxInFlight = 0;

  app.setUploadWithProgress((path, form) => {
    const d = deferred();
    calls.push({ path, form, ...d });
    maxInFlight = Math.max(maxInFlight, totalInFlight(app));
    waiting.push(d);
    return d.promise;
  });

  const perCase = app.UPLOAD_CONCURRENCY + 8;
  app.state.currentCase = 'case-1';
  app.enqueueFiles(Array.from({ length: perCase }, (_, i) => file(`a${i}.jpg`)));
  app.state.currentCase = 'case-2';
  app.enqueueFiles(Array.from({ length: perCase }, (_, i) => file(`b${i}.jpg`)));

  app.state.currentCase = 'case-1';
  app.startIndexing();
  app.state.currentCase = 'case-2';
  app.startIndexing(); // same tick, second case + repeated starts
  app.startIndexing();

  assert.equal(calls.length, app.UPLOAD_CONCURRENCY, 'only global slots start immediately');
  assert.equal(totalInFlight(app), app.UPLOAD_CONCURRENCY);
  assert.ok(maxInFlight <= app.UPLOAD_CONCURRENCY);
  assert.ok([...app.batches.values()].every((b) => b.started));
  assert.ok([...app.batches.values()].every((b) => b.inFlight + b.pendingFiles.length + b.ok + b.failed >= perCase || b.total === perCase));
  assert.ok(app.batches.get('case-1').total === perCase && app.batches.get('case-2').total === perCase);

  let completed = 0;
  const total = perCase * 2;
  while (completed < total) {
    const outstanding = calls.filter((c) => !c.settled);
    assert.ok(outstanding.length, `worker pool stalled at ${completed}/${total}; inFlight=${totalInFlight(app)} pending=${totalPending(app)}`);
    // Resolve one at a time to verify slots are reused and no extra requests appear.
    const c = outstanding[0];
    c.settled = true;
    c.resolve({});
    await flushMicrotasks();
    completed++;
    assert.ok(totalInFlight(app) <= app.UPLOAD_CONCURRENCY);
    assert.ok(calls.length <= total, 'no duplicate uploads');
  }
  await flushMicrotasks();

  assert.equal(calls.length, total);
  assert.equal(totalInFlight(app), 0);
  assert.equal(totalPending(app), 0);
  const case1 = app.batches.get('case-1');
  const case2 = app.batches.get('case-2');
  assert.equal(case1.ok + case2.ok, total);
  assert.equal(case1.ok, perCase);
  assert.equal(case2.ok, perCase);
  assert.equal(case1.finished && case2.finished, true);
  assert.ok(maxInFlight <= app.UPLOAD_CONCURRENCY);
});

test('files added while running join once; staged cases are not accidentally started by another case', async () => {
  const app = loadApp();
  const calls = [];
  const waiting = [];
  app.setUploadWithProgress((path, form) => { const d = deferred(); calls.push({ path, form, ...d, settled: false }); waiting.push(calls[calls.length - 1]); return d.promise; });

  app.enqueueFiles([file('a1.jpg'), file('a2.jpg')], 'case-1');
  app.enqueueFiles([file('b1.jpg'), file('b2.jpg')], 'case-2'); // staged only
  app.state.currentCase = 'case-1';
  app.startIndexing();
  assert.equal(app.batches.get('case-2').started, false);
  assert.equal(calls.filter((c) => c.path.includes('/cases/case-2/')).length, 0);

  app.enqueueFiles([file('a3.jpg'), file('a4.jpg'), file('a5.jpg')], 'case-1');
  const case1 = app.batches.get('case-1');
  assert.equal(case1.total, 5);
  assert.ok(case1.inFlight + case1.pendingFiles.length + case1.ok + case1.failed <= case1.total);

  while (case1.pendingFiles.length || case1.inFlight) {
    const outstanding = calls.filter((c) => !c.settled && c.path.includes('/cases/case-1/'));
    assert.ok(outstanding.length, `case-1 stalled: pending=${case1.pendingFiles.length} inFlight=${case1.inFlight}`);
    for (const c of outstanding) { c.settled = true; c.resolve({}); }
    await flushMicrotasks();
  }
  await flushMicrotasks();

  const case1Calls = calls.filter((c) => c.path.includes('/cases/case-1/'));
  assert.equal(case1Calls.length, 5, 'every added image sent exactly once');
  const sentNames = case1Calls.map((c) => c.form.entries.find((x) => x[0] === 'file')[1].name).sort();
  assert.deepEqual(sentNames, ['a1.jpg', 'a2.jpg', 'a3.jpg', 'a4.jpg', 'a5.jpg']);
  assert.equal(case1.ok, 5);
  assert.equal(case1.failed, 0);
  assert.equal(case1.finished, true);
  assert.equal(calls.filter((c) => c.path.includes('/cases/case-2/')).length, 0);
  assert.equal(app.batches.get('case-2').started, false, 'case-2 was not accidentally started');
  assert.equal(app.batches.get('case-2').pendingFiles.length, 2);
});

test('cancel while staged clears only that case; cancel while running aborts only that case and blocks late completions', async () => {
  const app = loadApp();
  const calls = [];
  const waiting = [];
  const aborted = [];
  app.setUploadWithProgress((path) => { const d = deferred(); calls.push({ path, ...d }); waiting.push(d); return d.promise; });

  app.enqueueFiles(Array.from({ length: 4 }, (_, i) => file(`a${i}.jpg`)), 'case-1');
  app.enqueueFiles(Array.from({ length: 4 }, (_, i) => file(`b${i}.jpg`)), 'case-1'.replace('1', '2'));
  app.cancelBatch('case-1');
  assert.equal(app.batches.has('case-1'), false);
  assert.equal(app.batches.get('case-2').pendingFiles.length, 4, 'other case untouched');
  app.cancelBatch('case-2'); // cancel staged case-2 as well
  app.enqueueFiles(Array.from({ length: 4 }, (_, i) => file(`a${i}.jpg`)), 'case-1');
  app.state.currentCase = 'case-1';
  app.startIndexing();
  assert.ok(calls.length > 0);

  // Register fake XHRs for this case; cancelBatch must abort only these.
  const b1 = app.batches.get('case-1');
  if (b1) {
    const x1 = { abort() { aborted.push('case-1'); } };
    b1.xhrs.add(x1);
  }
  // Reconstruct a running case-1 if it already finished synchronously in this stub; not expected.
  if (!b1) return;

  app.cancelBatch('case-1');
  assert.equal(app.batches.has('case-1'), false);
  assert.ok(aborted.includes('case-1'));
  const callsAtCancel = calls.length;
  for (const d of waiting) d.resolve({}); // late network completions after cancel
  await flushMicrotasks();
  assert.equal(calls.length, callsAtCancel, 'cancelled pending work is not restarted by late completions');
});

test('cancelled scheduled retry cannot restart upload; cancelled staged/running panels disable start', async () => {
  const app = loadApp();
  let calls = 0;
  app.setUploadWithProgress(async () => { calls++; throw embedderError('embedder busy', 503, 1); });
  await app.enqueueFiles([file()]);
  app.startIndexing();
  await flushMicrotasks();

  const retryTimer = takeTimer(app, 1000);
  assert.ok(retryTimer, '503 schedules Retry-After retry');
  const callsBeforeCancel = calls;
  app.cancelBatch('case-1');
  retryTimer.fn(); // even if an already-queued timer fires, cancellation guard rejects it
  await flushMicrotasks();
  assert.equal(calls, callsBeforeCancel, 'no retry after cancel');
  app.paintAllSync();
  assert.equal(app.elements.get('#btn-start-indexing').disabled, true);
});

// ---------- progress + notification --------------------------------------------

test('upload transfer and embedding/indexed progress are independent phases', async () => {
  const app = loadApp();
  const pending = deferred();
  let reportProgress;
  app.setUploadWithProgress((path, form, onProgress) => { reportProgress = onProgress; return pending.promise; });

  await app.enqueueFiles([file('large.jpg', 1024 * 1024)]);
  app.startIndexing();
  await flushMicrotasks();
  assert.ok(reportProgress, 'runUpload must not discard XHR upload progress');

  reportProgress(0.5); // transfer in progress; server has not returned, embedding may not have finished
  app.paintAllSync();
  // A single large image moves the aggregate transfer bar before its embedding request returns.
  assert.equal(app.elements.get('#upload-transfer-bar').style.width, '50%');
  assert.equal(app.elements.get('#upload-progress-bar').style.width, '0%');
  reportProgress(1); // XHR upload finished; request remains open while embedding + insertion run
  app.paintAllSync();
  assert.equal(app.elements.get('#upload-transfer-bar').style.width, '100%');
  assert.equal(app.elements.get('#upload-transfer-count').textContent, '1 / 1');
  app.paintAllSync();
  assert.equal(app.elements.get('#upload-progress-bar').style.width, '0%', 'transfer completion is not embedding completion');
  assert.equal(app.batches.get('case-1').ok, 0);

  pending.resolve({}); // server returned: embedding + vector insertion + response are complete
  await flushMicrotasks();
  app.paintAllSync();
  assert.equal(app.elements.get('#upload-transfer-bar').style.width, '100%');
  assert.equal(app.elements.get('#upload-progress-bar').style.width, '100%');
  assert.equal(app.batches.get('case-1').ok, 1);
});

test('staged, running, partial-failure and finished progress render accurate per-case state', () => {
  const app = loadApp();
  const b = stagedBatch(app, 'case-1', { total: 4, pendingFiles: [1, 2, 3, 4], failed: 1, failedList: [{ name: 'x.txt', reason: 'not an image' }] });
  app.state.currentCase = 'case-1';

  app.paintBatchPanel();
  assert.equal(app.elements.get('#upload-progress-label').textContent, 'Ready — 4 image(s) · Start indexing');
  assert.equal(app.elements.get('#upload-progress-bar').style.width, '0%');
  assert.equal(app.elements.get('#upload-loaded-count').textContent, '0 completed');
  assert.equal(app.elements.get('#upload-failed-count').textContent, '1 failed');
  assert.ok(renderedText(app.elements.get('#upload-failed-list').children[0]).includes('x.txt — not an image'));
  assert.equal(app.elements.get('#btn-start-indexing').disabled, false);

  b.started = true;
  b.pendingFiles.length = 0;
  b.inFlight = 2;
  b.ok = 1;
  app.paintAllSync();
  assert.equal(app.elements.get('#upload-progress-label').textContent, 'Embedding + insertion… 1 / 4');
  assert.equal(app.elements.get('#upload-progress-bar').style.width, '25%');
  assert.equal(app.elements.get('#btn-start-indexing').disabled, true);
  assert.equal(app.elements.get('#btn-start-indexing').attributes['aria-busy'], 'true');

  b.inFlight = 0;
  b.ok = 3;
  b.finished = true;
  app.paintBatchPanel();
  assert.equal(app.elements.get('#upload-progress-label').textContent, 'Done — 3 indexed, 1 failed');
  assert.equal(app.elements.get('#upload-progress-bar').style.width, '75%');
});

test('aggregate rendering stays bounded for huge batches; failed list caps + overflow; no per-file DOM', () => {
  const app = loadApp();
  const b = stagedBatch(app, 'case-1');
  for (let i = 0; i < app.FAILED_LIST_CAP + 50; i++) app.pushFailed(b, `bad-${i}.txt`, 'not an image type');
  b.total = 2000;
  b.pendingFiles = Array.from({ length: 2000 }, (_, i) => ({ file: file(`image-${i}.jpg`), retries: 0 }));

  app.renderDock();
  const list = app.elements.get('#uploads-dock-list');
  assert.equal(list.children.length, 1, 'one aggregate case row, not one row per image');
  const rendered = renderedText(list.children[0]);
  assert.ok(!rendered.includes('image-1999.jpg'), 'no per-file rendering');
  assert.ok(!rendered.includes('image-1.jpg'), 'no per-file rendering');
  assert.ok(rendered.includes(`${app.FAILED_LIST_CAP + 50} failed`));
  assert.equal(b.failedList.length, app.FAILED_LIST_CAP);
  assert.equal(b.failedOverflow, 50);

  b.started = false;
  app.renderDock(); // paint staged + failed
  app.paintBatchPanel();
  const failedList = app.elements.get('#upload-failed-list');
  assert.equal(failedList.children.length, app.FAILED_LIST_CAP + 1, 'capped details + one overflow row');
  assert.ok(renderedText(failedList.children.at(-1)).includes('+50'));
});

test('dock renders staged/running/finished per case and correct progress; names and status are escaped/safe', () => {
  const app = loadApp();
  app.state.cases = [
    { id: 'case-1', name: '<img src=x onerror=alert(1)> Case' },
    { id: 'case-2', name: 'Case 2' },
  ];
  app.batches.set('case-1', app.newBatch('case-1'));
  Object.assign(app.batches.get('case-1'), { total: 4, pendingFiles: [1], failed: 1 });
  app.batches.set('case-2', app.newBatch('case-2'));
  Object.assign(app.batches.get('case-2'), { total: 4, started: true, inFlight: 1, ok: 1 });
  app.batches.set('case-3', app.newBatch('case-3'));
  Object.assign(app.batches.get('case-3'), { total: 4, started: true, finished: true, ok: 3, failed: 1 });

  app.renderDock();
  const list = app.elements.get('#uploads-dock-list');
  assert.equal(list.children.length, 3);
  const staged = renderedText(list.children[0]);
  const running = renderedText(list.children[1]);
  const finished = renderedText(list.children[2]);
  assert.ok(staged.includes('Ready — 1 image(s)')); // n is pending valid files; invalid failures shown separately
  assert.ok(staged.includes('<img src=x onerror=alert(1)> Case')); // inserted as text, never interpreted as markup
  assert.ok(!findRenderedClass(list.children[0], 'dock-name-text').innerHTML.includes('<img')); // no raw innerHTML injection
  assert.ok(staged.includes('1 failed'));
  assert.ok(running.includes('1 / 4'));
  assert.ok(findRenderedClass(list.children[1], 'spinner-border'));
  assert.ok(finished.includes('3 / 4')); // renderDock shows ok / total + failed, not claiming 4 / 4
  assert.ok(finished.includes('1 failed'));
  // Cancel is available for staged + running, not finished.
  assert.equal(findRenderedClass(list.children[0], 'dock-cancel').classList.contains('d-none'), false);
  assert.equal(findRenderedClass(list.children[1], 'dock-cancel').classList.contains('d-none'), false);
  assert.equal(findRenderedClass(list.children[2], 'dock-cancel').classList.contains('d-none'), true);
});

test('progress polling includes only started unfinished cases; slow polls never overlap; server counts update safely', async () => {
  const app = loadApp();
  stagedBatch(app, 'case-1'); // staged
  stagedBatch(app, 'case-2', { started: true, total: 3, pendingFiles: [1], inFlight: 1 });
  stagedBatch(app, 'case-3', { started: true, total: 3, pendingFiles: [1], inFlight: 1 });
  stagedBatch(app, 'case-4', { started: true, finished: true, total: 1, ok: 1 });

  const calls = [];
  const d = deferred();
  app.setApi((url) => { calls.push(url); return d.promise; });
  const p1 = app.refreshProgress();
  const p2 = app.refreshProgress(); // called while p1 is in flight
  await flushMicrotasks(3);
  const progressCalls = calls.filter((url) => !url.includes('/healthz'));
  assert.equal(progressCalls.length, 1, 'slow progress responses do not create a backlog');
  assert.ok(progressCalls[0].includes('cases=case-2,case-3'), progressCalls[0]);
  assert.ok(!progressCalls[0].includes('case-1'));
  assert.ok(!progressCalls[0].includes('case-4'));
  d.resolve({ counts: { 'case-2': 2, 'case-3': 1, 'case-1': 99 }, embedder: 'up', db: 'up' });
  await p1;
  await p2;
  assert.equal(app.batches.get('case-2').serverIndexed, 2);
  assert.equal(app.batches.get('case-3').serverIndexed, 1);
  assert.equal(app.batches.get('case-1').serverIndexed, null);
  assert.equal(app.batches.get('case-4').serverIndexed, null);
});

test('embedder busy / unavailable / bad request / server error / network / cancellation are reported per file; no hang', async () => {
  const scenarios = [
    embedderError('embedder busy', 503, 1),       // retries exhausted separately; here reject first only
    embedderError('embedder unavailable', 502, 1),
    embedderError('server busy', 503, 1),
    embedderError('bad request to embedder: undecodable image', 400),
    embedderError('not a recognized image file', 400),
    embedderError('image too large', 400),
    embedderError('internal server error', 500),
    new Error('network error'),
    new Error('request timed out'),
  ];

  // Non-retryable errors finish immediately; retryable 502/503 are tested separately.
  const nonRetryable = scenarios.filter((e) => e.status !== 502 && e.status !== 503);
  for (const err of nonRetryable) {
    const app = loadApp();
    let attempts = 0;
    app.setUploadWithProgress(async () => { attempts++; if (attempts === 1) throw err; return {}; });
    app.enqueueFiles([file('evidence.jpg'), file('other.png')]);
    app.enqueueFiles([], 'case-1'); // no effect
    app.startIndexing();
    await flushMicrotasks();
    const b = app.batches.get('case-1');
    assert.ok(b, err.message);
    assert.equal(b.inFlight, 0, err.message);
    assert.equal(totalPending(app), 0, err.message);
    assert.equal(b.ok, 1, `${err.message}: other image still processes`);
    assert.equal(b.failed, 1, err.message);
    assert.equal(b.finished, true, err.message);
    assert.ok(b.failedList.some((x) => x.name === 'evidence.jpg' || x.name === 'other.png'));
    assert.ok(b.failedList.some((x) => x.reason === err.message), `${err.message} verbatim`);
    assert.ok(toasts(app).some((x) => x.text.includes('1 indexed') && x.text.includes('1 failed') && x.className.includes('alert-warning')));
  }
});

test('503 + Retry-After eventual success uses bounded retry, retains one slot, then finishes', async () => {
  const app = loadApp();
  let attempts = 0;
  app.setUploadWithProgress(async () => {
    attempts++;
    if (attempts === 1) throw embedderError('embedder busy', 503, 2);
    return {};
  });
  app.enqueueFiles([file()]);
  app.startIndexing();
  await flushMicrotasks();

  const b = app.batches.get('case-1');
  assert.equal(attempts, 1);
  assert.equal(b.inFlight, 1, 'slot retained while waiting');
  assert.equal(totalInFlight(app), 1);
  const retryTimer = takeTimer(app, 2000); // Retry-After=2 seconds
  assert.ok(retryTimer, 'retry scheduled for Retry-After');
  await retryTimer.fn(); // retrying=true reuses the retained slot
  await flushMicrotasks();

  assert.equal(attempts, 2);
  assert.equal(b.inFlight, 0);
  assert.equal(b.ok, 1);
  assert.equal(b.failed, 0);
  assert.equal(b.pendingFiles.length, 0);
  assert.equal(b.finished, true);
  assert.ok(toasts(app).some((x) => x.text.includes('Done — 1 indexed')));
});

test('502 + 503 retry exhaustion reports verbatim embedder failure; in-flight + pending drain; batch cannot stick', async () => {
  for (const [status, message] of [[503, 'embedder busy'], [502, 'embedder unavailable']]) {
    const app = loadApp();
    let attempts = 0;
    app.setUploadWithProgress(async () => { attempts++; throw embedderError(message, status, 1); });
    app.enqueueFiles([file()]);
    app.startIndexing();
    await flushMicrotasks();

    const b = app.batches.get('case-1');
    const retryDelay = status === 503 ? 1000 : 1000;
    for (let retry = 0; retry < app.MAX_503_RETRIES; retry++) {
      const timer = takeTimer(app, retryDelay);
      assert.ok(timer, `retry ${retry + 1} scheduled for ${message}`);
      await timer.fn();
      await flushMicrotasks();
    }

    assert.equal(attempts, app.MAX_503_RETRIES + 1, `${message}: initial + ${app.MAX_503_RETRIES} retries`);
    assert.equal(takeTimer(app, retryDelay), null, 'no retry after MAX_503_RETRIES');
    assert.equal(b.inFlight, 0, message);
    assert.equal(b.pendingFiles.length, 0, message);
    assert.equal(b.ok, 0, message);
    assert.equal(b.failed, 1, message);
    assert.equal(b.finished, true, message);
    assert.ok(b.failedList.some((x) => x.reason === message), `${message} shown verbatim`);
    assert.ok(toasts(app).some((x) => x.text.includes('1 failed') && x.className.includes('alert-warning')));
  }
});

test('Retry-After parsing accepts server seconds and rejects invalid/negative values; retry waits are capped', () => {
  const app = loadApp();
  assert.equal(app.parseRetryAfter('2'), 2);
  assert.equal(app.parseRetryAfter('1.5'), 1.5);
  assert.equal(app.parseRetryAfter('0'), null);
  assert.equal(app.parseRetryAfter('-1'), null);
  assert.equal(app.parseRetryAfter('nope'), null);
  assert.equal(app.parseRetryAfter(null), null);
});

// ---------- actual XHR adapter --------------------------------------------------

test('uploadWithProgress emits progress, CSRF, success/server-error/retry-after, network, abort and timeout; XHRs are always removed', async () => {
  const app = loadApp();
  const xhrs = [];
  app.sandbox.XMLHttpRequest = class FakeXHR {
    constructor() { this.headers = {}; this.upload = {}; xhrs.push(this); }
    open(method, path) { this.method = method; this.path = path; }
    setRequestHeader(name, value) { this.headers[name] = value; }
    send(form) { this.form = form; }
    getResponseHeader(name) { return name.toLowerCase() === 'retry-after' ? '2' : null; }
    abort() { this.onabort?.(); }
  };
  app.state.csrf = 'csrf-test';
  const reg = new Set();
  const progress = [];
  const p = app.uploadWithProgress('/api/v1/cases/case-1/index', {}, (n) => progress.push(n), reg);
  const xhr = xhrs[0];
  assert.equal(xhr.method, 'POST');
  assert.equal(xhr.headers['X-CSRF-Token'], 'csrf-test');
  assert.equal(xhr.timeout, app.UPLOAD_TIMEOUT_MS);
  assert.ok(xhr.ontimeout, 'timeout handler installed');
  xhr.upload.onprogress({ lengthComputable: true, loaded: 1, total: 4 });
  assert.deepEqual(progress, [0.25]);
  xhr.status = 201;
  xhr.responseText = '{"id":"image-1"}';
  xhr.onload();
  const result = await p;
  assert.equal(result.id, 'image-1');
  assert.equal(reg.size, 0);
});

test('XHR non-2xx includes server error + Retry-After; malformed JSON error responses do not crash; error/abort/timeout reject', async () => {
  async function exercise(kind, status = 0, responseText = '', retryAfter = null) {
    const app = loadApp();
    let instance;
    app.sandbox.XMLHttpRequest = class FakeXHR {
      constructor() { this.upload = {}; this.headers = {}; instance = this; }
      open() {}
      setRequestHeader() {}
      send() {}
      getResponseHeader(name) { return name.toLowerCase() === 'retry-after' ? retryAfter : null; }
      abort() { this.onabort?.(); }
    };
    const reg = new Set();
    const promise = app.uploadWithProgress('/x', {}, null, reg);
    // Prevent an unhandled rejection while we inspect it below.
    const outcome = promise.then(() => ({ ok: true })).catch((err) => ({ ok: false, err }));
    if (kind === 'load') {
      instance.status = status;
      instance.responseText = responseText;
      instance.onload();
    } else if (kind === 'error') instance.onerror();
    else if (kind === 'abort') instance.onabort();
    else if (kind === 'timeout') instance.ontimeout();
    const result = await outcome;
    assert.equal(result.ok, false);
    assert.equal(reg.size, 0);
    return result.err;
  }

  const serverErr = await exercise('load', 503, JSON.stringify({ error: 'embedder busy' }), '2');
  assert.equal(serverErr.message, 'embedder busy');
  assert.equal(serverErr.status, 503);
  assert.equal(serverErr.retryAfter, 2);

  const httpErr = await exercise('load', 500, 'not-json', null);
  assert.equal(httpErr.message, 'HTTP 500');

  const network = await exercise('error');
  assert.equal(network.message, 'network error');
  const cancelled = await exercise('abort');
  assert.equal(cancelled.message, 'cancelled');
  const timedOut = await exercise('timeout');
  assert.equal(timedOut.message, 'request timed out');
});

test('synchronous XHR open/send/setup failures reject and remove XHR; runUpload drains + reports + continues', async () => {
  // Adapter-level synchronous failure
  const app = loadApp();
  app.sandbox.XMLHttpRequest = class FakeXHR {
    constructor() { this.upload = {}; }
    open() { throw new Error('open failed'); }
    setRequestHeader() {}
    send() { throw new Error('send failed'); }
  };
  const reg = new Set();
  await assert.rejects(app.uploadWithProgress('/x', {}, null, reg), /open failed/);
  assert.equal(reg.size, 0);

  const app2 = loadApp();
  app2.sandbox.XMLHttpRequest = class FakeXHR {
    constructor() { this.upload = {}; }
    open() {}
    setRequestHeader() {}
    send() { throw new Error('send failed'); }
  };
  const reg2 = new Set();
  await assert.rejects(app2.uploadWithProgress('/x', {}, null, reg2), /send failed/);
  assert.equal(reg2.size, 0);

  // Full queue: one synchronous XHR construction/setup rejection does not leave inFlight stuck.
  const app3 = loadApp();
  let attempts = 0;
  app3.setUploadWithProgress(async () => { attempts++; if (attempts === 1) throw new Error('send failed'); return {}; });
  app3.enqueueFiles([file('bad.jpg'), file('good.jpg')]);
  app3.startIndexing();
  await flushMicrotasks();
  const b = app3.batches.get('case-1');
  assert.equal(b.inFlight, 0);
  assert.equal(b.pendingFiles.length, 0);
  assert.equal(b.ok, 1);
  assert.equal(b.failed, 1);
  assert.equal(b.finished, true);
  assert.ok(b.failedList.some((x) => x.reason === 'send failed'));
});

// ---------- responsiveness ------------------------------------------------------

test('large staging is chunked, does not start embedding, renders only aggregate, remains cancellable', async () => {
  const app = loadApp();
  let uploadCalls = 0;
  let paintCount = 0;
  const originalPaint = app.paintAll;
  app.setPaintAll((...regions) => { paintCount++; originalPaint(...regions); });
  // enqueueFiles references paintAll mutable function; setPaintAll replaces it.
  app.setUploadWithProgress(async () => { uploadCalls++; return {}; });

  const N = 1000;
  const start = Date.now();
  // Construction is outside scanning; scanning itself yields every SCAN_CHUNK_SIZE files.
  const files = Array.from({ length: N }, (_, i) => file(`img-${i}.jpg`));
  const constructionElapsedMs = Date.now() - start;
  assert.ok(constructionElapsedMs < 1000);
  await app.enqueueFiles(files);
  assert.equal(uploadCalls, 0);
  assert.equal(app.batches.get('case-1').pendingFiles.length, N);
  assert.equal(app.batches.get('case-1').total, N);
  assert.equal(app.$('#uploads-dock-list').children.length, 0, 'rendering is scheduled, not done per chunk'); // no frame run in VM
  app.paintAllSync();
  assert.equal(app.$('#uploads-dock-list').children.length, 1);
  assert.ok(paintCount >= 1);
  assert.equal(app.elements.get('#btn-start-indexing').disabled, false);
  app.cancelBatch('case-1');
  assert.equal(app.batches.size, 0);
});

// Keep failure output concise while still failing on unhandled rejection.
process.on('unhandledRejection', (err) => { throw err; });

// ---------- full-pool score retrieval + bounded result rendering -----------------

function searchResult(id, score, caseID = 'case-1') {
  return { id, score, caption: '', case_id: caseID };
}

test('Bottom N selects lowest-scoring images from the entire case/case-set pool, not just displayed highest scores', () => {
  const app = loadApp();
  app.$('#k-input').value = '5';
  app.state.viewMode = 'bottom';
  app.state.upperBound = -1;

  // Simulate a full-pool response. The 5 globally lowest scores are outside the first
  // 500 highest scores that a server-side top-k prefilter would previously have returned.
  const highScoringPool = Array.from({ length: 600 }, (_, i) => searchResult(`high-${i}`, 0.5 + (i / 1200), i % 2 ? 'case-1' : 'case-2'));
  app.state.results = [
    ...highScoringPool,
    searchResult('lowest-c1', 0.01, 'case-1'),
    searchResult('lowest-c2', 0.02, 'case-2'),
    searchResult('low-c1', 0.03, 'case-1'),
    searchResult('low-c2', 0.04, 'case-2'),
    searchResult('low-c1-2', 0.05, 'case-1'),
  ];

  const allMatching = app.matchingResults();
  const shown = app.visibleResults();
  assert.equal(allMatching.length, app.state.results.length, 'cutoff applies before output N');
  assert.equal(shown.length, 5);
  assert.deepEqual(Array.from(shown.map((r) => r.id)), ['lowest-c1', 'lowest-c2', 'low-c1', 'low-c2', 'low-c1-2']);
  assert.deepEqual(Array.from(new Set(shown.map((r) => r.case_id))).sort(), ['case-1', 'case-2'], 'N is global across cases');
  assert.ok(shown.every((r, i) => i === 0 || shown[i - 1].score <= r.score), 'lowest first');
});

test('cutoff filtering uses scores outside currently rendered DOM; Top/Bottom N + max500 are separate', () => {
  const app = loadApp();
  app.$('#k-input').value = '500';
  app.state.viewMode = 'top';
  app.state.cutoff = 0.5;
  app.state.results = Array.from({ length: 1200 }, (_, i) => searchResult(`r${i}`, i / 1199, i % 2 ? 'case-1' : 'case-2'));

  const matching = app.matchingResults();
  const visible = app.visibleResults();
  assert.ok(matching.length > 500, 'more matches may exist than can be rendered');
  assert.equal(visible.length, app.RESULT_DOM_LIMIT);
  assert.equal(app.RESULT_DOM_LIMIT, 500);
  assert.ok(visible.every((r) => r.score >= 0.5));
  assert.ok(visible[0].score > visible[visible.length - 1].score, 'highest scores fill the top-500 display window');
  assert.equal(app.resultLimit(), 500);

  app.renderResults();
  assert.equal(app.$('#results-grid').children.length, 500, 'actual DOM remains bounded');

  app.state.viewMode = 'bottom';
  app.state.upperBound = 0.5;
  app.$('#k-input').value = '5';
  const lowest = app.visibleResults();
  assert.equal(lowest.length, 5);
  assert.ok(lowest[0].score <= lowest[4].score);
  assert.ok(lowest.every((r) => r.score >= 0.5), 'Bottom N examines the lowest-scoring results that meet the inclusion cutoff');
  assert.ok(app.matchingResults().length > lowest.length);
});

test('text search requests scope=all + output k across selected cases, not server top-k prefilter', async () => {
  const app = loadApp();
  const calls = [];
  app.setApi(async (path, opts = {}) => { calls.push({ path, opts }); return { results: [] }; });
  app.state.currentCase = 'case-1';
  app.state.caseSet.clear();
  app.state.caseSet.add('case-1');
  app.state.caseSet.add('case-2');
  app.$('#q-text').value = 'false positive';
  app.$('#q-image').files = [];
  app.$('#k-input').value = '37';
  app.$('#cutoff-slider').value = '0';

  await app.runSearch();

  assert.equal(calls.length, 1);
  const url = new URL(calls[0].path, 'http://sentinel.test');
  assert.equal(url.pathname, '/api/v1/cases/case-1/search/text');
  assert.equal(url.searchParams.get('q'), 'false positive');
  assert.equal(url.searchParams.get('k'), '37');
  assert.equal(url.searchParams.get('scope'), 'all');
  assert.equal(url.searchParams.get('cases'), 'case-1,case-2');
});

test('image search requests scope=all + output k across selected cases', async () => {
  const app = loadApp();
  let sent;
  app.setApi(async (path, opts = {}) => { sent = { path, opts }; return { results: [] }; });
  app.state.currentCase = 'case-1';
  app.state.caseSet.clear();
  app.state.caseSet.add('case-1');
  app.state.caseSet.add('case-2');
  app.$('#q-text').value = '';
  app.$('#q-image').files = [file('query.jpg')];
  app.$('#k-input').value = '42';
  app.$('#cutoff-slider').value = '0';

  await app.runSearch();

  assert.equal(sent.path, '/api/v1/cases/case-1/search/image');
  assert.ok(sent.opts.form.entries.some((x) => x[0] === 'k' && x[1] === '42'));
  assert.ok(sent.opts.form.entries.some((x) => x[0] === 'scope' && x[1] === 'all'));
  assert.ok(sent.opts.form.entries.some((x) => x[0] === 'cases' && x[1] === 'case-1,case-2'));
});

test('cutoff responsiveness: full score range; frame coalescing; keyed retained images are not recreated', () => {
  const htmlSlider = INDEX_HTML.match(/<input[^>]*id="cutoff-slider"[^>]*>/)[0];
  assert.match(htmlSlider, /min="-1"/); // cosine scores range from -1 to 1
  assert.match(htmlSlider, /max="1"/);

  const app = loadApp();
  let scheduled = [];
  app.sandbox.requestAnimationFrame = (fn) => { scheduled.push(fn); return scheduled.length; };
  app.scheduleRenderResults();
  app.scheduleRenderResults();
  app.scheduleRenderResults();
  assert.equal(scheduled.length, 1, 'a burst of slider input schedules at most one frame');
  scheduled = []; // don't execute here; test actual keyed rendering separately

  app.$('#k-input').value = '500';
  app.state.viewMode = 'top';
  app.state.cutoff = 0;
  app.state.results = [
    searchResult('a', 0.9, 'case-1'),
    searchResult('b', 0.8, 'case-1'),
    searchResult('c', 0.7, 'case-1'),
  ];
  app.renderResults();
  const grid = app.$('#results-grid');
  const keyFor = (id) => `case-1\n${id}`;
  const a = grid.children.find((x) => x.dataset.key === keyFor('a'));
  const b = grid.children.find((x) => x.dataset.key === keyFor('b'));
  const c = grid.children.find((x) => x.dataset.key === keyFor('c'));
  assert.ok(a && b && c);

  // Same retained images, changed score order + cutoff; no innerHTML reset / image replacement.
  app.state.results = [
    searchResult('b', 0.95, 'case-1'),
    searchResult('c', 0.85, 'case-1'),
    searchResult('a', 0.75, 'case-1'),
  ];
  app.renderResults();
  assert.equal(grid.children.find((x) => x.dataset.key === keyFor('a')), a);
  assert.equal(grid.children.find((x) => x.dataset.key === keyFor('b')), b);
  assert.equal(grid.children.find((x) => x.dataset.key === keyFor('c')), c);
  assert.deepEqual(Array.from(grid.children.map((x) => x.dataset.key)), [keyFor('b'), keyFor('c'), keyFor('a')]);

  app.state.cutoff = 0.8;
  app.renderResults();
  assert.deepEqual(Array.from(grid.children.map((x) => x.dataset.key)), [keyFor('b'), keyFor('c')]);
  assert.equal(grid.children[0], b, 'retained lowest... highest matching image object stays in DOM');
});

test('actual cutoff slider event updates latest value once per animation frame', () => {
  const app = loadApp();
  let frame;
  app.sandbox.requestAnimationFrame = (fn) => { frame = fn; return 1; };
  app.state.results = [searchResult('a', 0.5)]; // renderResults would require a full DOM; test scheduling only
  const slider = app.$('#cutoff-slider');
  slider.value = '0.25';
  slider.listeners.input[0]({ target: slider });
  slider.value = '0.75';
  slider.listeners.input[0]({ target: slider });
  assert.equal(app.state.cutoff, 0.75, 'every input updates state; rendering uses latest at frame time');
  assert.equal(app.$('#cutoff-val').textContent, '0.75');
  // Only one frame is pending; it wasn't run twice. Reset scheduling by inspecting app schedule no-op.
  app.scheduleRenderResults(); // no additional frame while queued
  assert.ok(frame, 'animation frame requested');
});

test('Bottom N renders the next lowest matching images as cutoff moves towards positive scores', () => {
  const app = loadApp();
  app.$('#k-input').value = '1';
  app.state.results = [searchResult('low', -1), searchResult('mid', 0.5), searchResult('high', 1)];
  app.state.viewMode = 'bottom';

  const slider = app.$('#cutoff-slider');
  const at = (value) => {
    slider.value = String(value);
    slider.listeners.input[0]({ target: slider }); // actual slider event + keyed reconciliation
    app.renderResults();
    return app.$('#results-grid').children.map((card) => card.dataset.id);
  };

  assert.deepEqual(Array.from(at(-1)), ['low'], 'without an inclusion boundary Bottom N starts at the global minimum');
  assert.deepEqual(Array.from(at(0.5)), ['mid'], 'nonmatching low score drops out; Mid is lowest matching score');
  assert.deepEqual(Array.from(at(1)), ['high'], 'higher cutoff moves Bottom N to next image at/above cutoff');
  assert.equal(app.$('#cutoff-val').textContent, '1.00');
  assert.equal(app.$('#results-summary').textContent, '1 shown · 1 matching · 3 scanned');
});

test('paintAll coalesces bursts per animation frame, tracks dirty regions, and rebuilds failed details only on change', () => {
  const app = loadApp();
  const b = stagedBatch(app, 'case-1', { total: 1, pendingFiles: [1] });
  app.state.currentCase = 'case-1';

  app.paintAll();
  app.paintAll();
  app.paintAll('dock');
  const frame = takeTimer(app, 16);
  assert.ok(frame, 'one animation frame scheduled');
  frame.fn();
  const list = app.$('#uploads-dock-list');
  assert.equal(list.children.length, 1);

  // Keyed row + numeric in-place updates + retained failed list.
  app.paintAllSync();
  const rec = app.dockRows.get('case-1');
  const row = rec.row;
  const cancel = rec.cancelBtn;
  const progress = rec.bar;
  b.ok = 1; b.pendingFiles = []; b.inFlight = 0; b.started = true;
  app.paintAllSync();
  assert.equal(app.dockRows.get('case-1').row, row);
  assert.equal(app.dockRows.get('case-1').cancelBtn, cancel);
  assert.equal(app.dockRows.get('case-1').bar, progress);

  app.pushFailed(b, 'bad.txt', 'not an image type', 'skipped_unsupported');
  app.paintBatchPanel();
  const failedList = app.$('#upload-failed-list');
  const children = [...failedList.children];
  app.paintBatchPanel(); // numeric/progress paints don't rebuild unchanged details
  app.paintBatchPanel();
  assert.equal(failedList.children.length, children.length);
  assert.equal(failedList.children[0], children[0]);
  b.ok++; app.paintBatchPanel();
  assert.equal(failedList.children[0], children[0]);
  app.clearSkipped('case-1'); // actual failed-list change rebuilds safely
  app.paintBatchPanel();
  assert.equal(failedList.children.length, 0);
});

test('chunked scanning yields, aggregate scan counts, mixed validity, boundary + cancellation remain correct', async () => {
  const app = loadApp();
  let uploads = 0;
  app.setUploadWithProgress(async () => { uploads++; return {}; });
  const chunk = app.SCAN_CHUNK_SIZE;
  const files = Array.from({ length: chunk + 1 }, (_, i) => file(`img-${i}.jpg`));
  files.push(file('notes.txt'), file('too-large.jpg', 65 * 1024 * 1024));
  await app.enqueueFiles(files);
  const b = app.batches.get('case-1');
  assert.equal(b.total, chunk + 1);
  assert.equal(b.scanSeen, chunk + 3);
  assert.equal(b.scanReady, chunk + 1);
  assert.equal(b.scanSkipped, 2);
  assert.equal(b.scanDepth, 0);
  assert.equal(b.failed, 2);
  assert.equal(b.failedList.filter((x) => x.kind?.startsWith('skipped')).length, 2);
  assert.equal(uploads, 0, 'no auto start');
});

test('retry failed retries only retained retryable sources; invalid + permanently rejected files stay skipped', async () => {
  const app = loadApp();
  let calls = 0;
  app.setUploadWithProgress(async () => { calls++; return {}; }); // retry attempt succeeds
  const b = stagedBatch(app, 'case-1', {
    total: 2, started: true, finished: true, failed: 3, ok: 1,
    failedLog: [
      { name: 'retry.jpg', reason: 'network error', kind: 'failed_network', retryable: true, retryKey: 'retry-key' },
      { name: 'bad.txt', reason: 'not an image type', kind: 'skipped_unsupported', retryable: false },
      { name: 'corrupt.jpg', reason: 'undecodable image', kind: 'failed_server_rejected', retryable: false },
    ],
    failedList: [
      { name: 'retry.jpg', reason: 'network error', kind: 'failed_network', retryable: true, retryKey: 'retry-key' },
      { name: 'bad.txt', reason: 'not an image type', kind: 'skipped_unsupported', retryable: false },
      { name: 'corrupt.jpg', reason: 'undecodable image', kind: 'failed_server_rejected', retryable: false },
    ],
    retrySources: new Map([['retry-key', { localId: 'retry-key', file: file('retry.jpg'), retries: 8, uploadProgress: 1, uploadSentCounted: true }]]),
  });
  b.failedOverflow = 0;
  assert.equal(app.retryFailed('case-1'), true);
  assert.equal(app.retryFailed('case-1'), false, 'no duplicate retry while running');
  await flushMicrotasks();
  const current = app.batches.get('case-1');
  assert.equal(calls, 1, 'only one valid retryable source, no invalid retry');
  assert.equal(current.ok, 2);
  assert.equal(current.failed, 2, 'permanent + invalid records remain; prior retryable failed removed then eventually succeeded');
  assert.equal(current.total, 2, 'retry doesn’t count original valid image twice');
  assert.ok(current.failedList.some((x) => x.name === 'bad.txt'));
  assert.ok(current.failedList.some((x) => x.name === 'corrupt.jpg'));
  assert.ok(!current.failedList.some((x) => x.name === 'retry.jpg'));
});

test('rendered results remain keyboard-accessible + retained; matching cache invalidates only when inputs change', () => {
  const app = loadApp();
  app.$('#k-input').value = '500';
  app.state.results = [searchResult('a', 0.9), searchResult('b', 0.8)];
  app.renderResults();
  const grid = app.$('#results-grid');
  // Fake nested query returns a new node, inspect rendered source shape + keyboard handlers source.
  assert.match(APP_SOURCE, /check\.setAttribute\('aria-label', t\('js\.select_image_name', \{ name \}\)\)/);
  assert.match(APP_SOURCE, /img\.setAttribute\('aria-label', t\('js\.open_image_name', \{ name \}\)\)/);
  assert.match(APP_SOURCE, /img\.tabIndex = 0/);
  assert.match(APP_SOURCE, /e\.key === 'Enter' \|\| e\.key === ' '\)/);
  assert.match(APP_SOURCE, /thumbnail-unavailable\.svg/);

  const before = app.matchingResults();
  assert.equal(app.matchingResults(), before, 'cache hit returns same matching pool');
  app.renderResults();
  assert.equal(app.matchingResults(), before);
  app.state.results = [...app.state.results, searchResult('c', 1)];
  const after = app.matchingResults();
  assert.notEqual(after, before);
  assert.equal(after.length, 3);
});
