// 初回の準備。llama-server の導入、モデルの登録と削除、反映の再起動。このPCだけ。
import { t, coded } from './i18n.js';
import { el, add, button, field, select, input, ask, api, errorText, toast, number, setText, show as visible } from './ui.js';
import { S, isAdmin } from './store.js';

let boxes = null;   // 区画ごとに、変わった所だけ描き直す
let data = null;    // /setup の結果
let loadError = '';
let plan = null;    // 確認中の取得内容
let kind = '';      // 選んだビルドの種類
let probe = null;   // 読み取ったモデル(入力欄の値を持つ)
let path = '';
let problem = { engine: '', model: '' };
let working = false;
let timer = 0;
let seen = '';

const signature = () => S.role + JSON.stringify([S.setup, S.models.map((m) => m.name)]);
const size = (bytes) => (bytes >= 1e9 ? `${(bytes / 1e9).toFixed(1)} GB` : `${(bytes / 1e6).toFixed(1)} MB`);
const section = (title, ...kids) => add(el('section', 'card stack'), el('h3', '', t(title)), ...kids);
const errorLine = (text) => {
  if (!text) return null;
  const p = el('p', 'error-text', text);
  p.setAttribute('role', 'alert');
  return p;
};

export function show(container) {
  const head = el('h2', '', t('setupTitle'));
  boxes = { restart: el('div'), engine: el('div'), add: el('div'), list: el('div'), intro: el('p', 'muted') };
  container.replaceChildren(head, boxes.intro, boxes.restart, add(el('div', 'grid'), boxes.engine, boxes.add, boxes.list));
  boxes.list.className = 'span';
  load();
}

export function onState() {
  if (boxes && signature() !== seen) load();
}

async function load() {
  clearTimeout(timer);
  seen = signature();
  if (!isAdmin()) { data = null; loadError = t('adminOnly'); draw(); return; }
  const r = await api('setup');
  if (r.ok) { data = r.data; loadError = ''; } else loadError = errorText(r);
  draw();
  // 導入中と再起動待ちは、進み具合を取り直す
  if (S.view === 'setup' && (!r.ok || data.install.state === 'running' || data.restart.pending)) timer = setTimeout(load, 1000);
}

// apply は操作の結果(/setup の形)を反映する。
function apply(r) {
  working = false;
  if (r.ok) data = r.data;
  load();
  return r.ok;
}

// put は内容が変わった区画だけを差し替える。入力中の欄を作り直さないため。
function put(name, key, build) {
  const box = boxes[name];
  const sig = JSON.stringify(key);
  if (box.dataset.sig === sig) return;
  box.dataset.sig = sig;
  const node = build();
  box.replaceChildren(...(node ? [node] : []));
  box.hidden = !node;
}

function draw() {
  setText(boxes.intro, data ? t('setupIntro') : loadError || t('loading'));
  visible(boxes.intro, true);
  for (const k of ['restart', 'engine', 'add', 'list']) if (!data) { boxes[k].hidden = true; boxes[k].dataset.sig = ''; }
  if (!data) return;
  put('restart', [data.needsRestart, data.restart, working], restartBox);
  put('engine', [data.engine, data.install.state, data.install.error, plan, kind, problem.engine, working], engineBox);
  put('add', [probe && probe.path, data.engine.found, problem.model, working], addBox);
  put('list', [data.models, data.defaultModel, working], listBox);
  if (data.install.state === 'running') {
    const bar = boxes.engine.querySelector('progress');
    bar.max = data.install.total || 1;
    bar.value = data.install.done;
    setText(boxes.engine.querySelector('.count'), t('installProgress', { done: size(data.install.done), total: size(data.install.total) }));
  }
}

// ---------- 反映 ----------

async function restart(cancel) {
  working = true;
  draw();
  const r = await api('restart', { cancel });
  working = false;
  if (!r.ok) toast(errorText(r), null, true);
  load();
}

function restartBox() {
  const pending = data.restart.pending;
  if (!pending && !data.needsRestart) return null;
  const b = button(t(pending ? 'restartStop' : 'restartNow'), pending ? '' : 'btn-primary', () => restart(pending));
  b.disabled = working;
  const box = add(el('div', 'notice notice-warn stack'),
    el('strong', '', t(pending ? 'restartWaiting' : 'restartNeeded')),
    el('p', '', pending ? t('restartWaitingD', { n: data.restart.waiting }) : t('restartNeededD')),
    add(el('div', 'actions end'), b));
  box.setAttribute('role', 'status');
  return box;
}

// ---------- llama-server ----------

async function loadPlan(next) {
  problem.engine = '';
  working = true;
  draw();
  const r = await api('setup/engine/plan' + (next ? `?kind=${encodeURIComponent(next)}` : ''));
  working = false;
  if (r.ok) { plan = r.data; kind = plan.kind; } else { plan = null; problem.engine = errorText(r); }
  draw();
}

async function install() {
  working = true;
  draw();
  const r = await api('setup/engine/install', { planId: plan.id, kind: plan.kind });
  if (!r.ok) problem.engine = errorText(r);
  plan = null;
  apply(r);
}

async function cancelInstall() {
  apply(await api('setup/engine/cancel', {}));
}

function planView() {
  const files = add(el('ul', 'plain'), ...plan.files.map((f) =>
    add(el('li', 'subcard'), el('strong', '', f.name), el('p', 'muted', size(f.size)), el('p', 'muted', f.url))));
  const go = button(t('installGo', { size: size(plan.total) }), 'btn-primary', install);
  go.disabled = working;
  const pick = select(plan.kinds.map((k) => [k, t('kind_' + k)]), plan.kind, (v) => loadPlan(v));
  return add(el('div', 'stack'),
    field(t('installKind'), t('installKindD'), pick),
    el('p', '', t('installFrom', { tag: plan.tag })), files,
    ...plan.licenses.map((l) => el('p', 'muted', t('license_' + l.replace('.', '_')))),
    add(el('div', 'actions end'), button(t('cancelDialog'), '', () => { plan = null; draw(); }), go));
}

function engineBox() {
  const e = data.engine;
  const i = data.install;
  const state = add(el('p', 'badges'), el('span', 'badge' + (e.found ? '' : ' badge-warn'), t(e.found ? 'engineReady' : 'engineNone')),
    e.version && el('span', 'badge', e.version));
  const kids = [state, el('p', 'muted', e.path)];
  if (e.custom) kids.push(el('p', 'muted', t('engineCustom')));
  if (i.state === 'running') {
    const bar = el('progress');
    bar.setAttribute('aria-label', t('engineTitle'));
    kids.push(bar, el('p', 'count'), add(el('div', 'actions end'), button(t('installCancel'), '', cancelInstall)));
  } else {
    if (i.state === 'failed') kids.push(errorLine(t('installFailed', { why: i.error })));
    if (i.state === 'cancelled') kids.push(el('p', 'muted', t('installCancelled')));
    if (i.state === 'done') kids.push(el('p', '', t('installDone')));
    kids.push(errorLine(problem.engine));
    if (plan) kids.push(planView());
    else if (e.supported) {
      const b = button(t(e.found ? 'installAgain' : 'installCheck'), e.found ? '' : 'btn-primary', () => loadPlan(''));
      b.disabled = working;
      kids.push(add(el('div', 'actions end'), b));
    } else kids.push(el('p', 'muted', t('installUnsupported')));
  }
  return section('engineTitle', ...kids);
}

// ---------- モデルの登録 ----------

async function inspect() {
  problem.model = '';
  probe = null;
  if (!path.trim()) { problem.model = t('pathEmpty'); draw(); return; }
  working = true;
  draw();
  const r = await api('setup/models/inspect', { path });
  working = false;
  if (r.ok) probe = r.data; else problem.model = errorText(r);
  draw();
}

async function register() {
  working = true;
  problem.model = '';
  draw();
  const optional = (v) => (v === null || v === '' ? null : Number(v));
  const r = await api('setup/models', {
    path: probe.path, name: probe.name, ctxSize: Number(probe.ctxSize), slots: Number(probe.slots), gpuLayers: optional(probe.gpuLayers),
  });
  if (r.ok) {
    toast(t('added', { name: probe.name }));
    probe = null;
    path = '';
    boxes.add.dataset.sig = '';
  } else problem.model = errorText(r);
  apply(r);
}

function probeForm() {
  const bind = (key, type, label, desc) => {
    const i = input(type, probe[key] ?? '', (v) => { probe[key] = v; });
    if (type === 'number') { i.min = '0'; i.inputMode = 'numeric'; }
    return field(t(label), desc, i);
  };
  const facts = el('dl', 'facts');
  const fact = (k, v) => add(facts, add(el('div'), el('dt', '', t(k)), el('dd', '', v)));
  fact('fileSize', size(probe.sizeBytes));
  if (probe.arch) fact('arch', probe.arch);
  if (probe.ctxLength) fact('ctxMax', number(probe.ctxLength));
  if (probe.layers) fact('layers', number(probe.layers));
  if (probe.freeVramMB !== null && probe.freeVramMB !== undefined) fact('vramFree', `${(probe.freeVramMB / 1024).toFixed(1)} GB`);
  const ok = button(t('register'), 'btn-primary', register);
  ok.disabled = working;
  return add(el('div', 'stack'), facts,
    bind('name', 'text', 'modelName', t('modelNameD')),
    add(el('div', 'pair'), bind('ctxSize', 'number', 'ctx', ''), bind('slots', 'number', 'slotsLabel', '')),
    bind('gpuLayers', 'number', 'gpuLayers', t('gpuLayersD')),
    add(el('div', 'actions end'), ok));
}

function addBox() {
  const i = input('text', path, (v) => { path = v; });
  i.spellcheck = false;
  i.maxLength = 1100;
  i.addEventListener('keydown', (e) => { if (e.key === 'Enter') inspect(); });
  const check = button(t('pathCheck'), probe || !data.engine.found ? '' : 'btn-primary', inspect);
  check.disabled = working;
  return section('addTitle', field(t('pathLabel'), t('pathD'), i),
    add(el('div', 'actions end'), check), errorLine(problem.model), probe && probeForm());
}

// ---------- 登録済み ----------

async function remove(m) {
  if (!await ask(t('removeTitle', { name: m.name }), t('removeText'), [[t('removeDo'), 'btn-solid-danger']])) return;
  working = true;
  const r = await api(`setup/models/${encodeURIComponent(m.name)}/remove`, {});
  if (!r.ok) toast(errorText(r), null, true);
  apply(r);
}

function listBox() {
  const items = data.models.map((m) => {
    const del = button(t('removeDo'), 'btn-danger', () => remove(m));
    del.disabled = working;
    del.setAttribute('aria-label', t('removeTitle', { name: m.name }));
    return add(el('li', 'subcard stack'), el('strong', '', m.name),
      add(el('p', 'badges'), m.name === data.defaultModel && el('span', 'badge', t('isDefault')),
        m.missing && el('span', 'badge badge-warn', coded('x_', 'model_missing', t('fileMissing')))),
      el('p', 'muted', m.path), add(el('div', 'actions end'), del));
  });
  return section('regModels', items.length ? add(el('ul', 'subcards'), ...items) : el('p', 'muted', t('noModels')));
}
