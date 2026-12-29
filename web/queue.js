// キュー画面。行の操作、並べ替え、停止条件や空の状態の案内。
import { t, has, lang, coded } from './i18n.js';
import { $, el, add, button, icon, setText, show, announce, clock, duration, money, issue, api, fail, toast, closeToast, fit, ask, setFocusFallback } from './ui.js';
import { S, bundle, canQueue, isAdmin } from './store.js';

const CLASSES = [0, 1, 2, 3].map((c) => t('cls' + c));
const SOURCES = ['', t('src1'), t('src2'), t('src3')]; // 利用者・リクエスト・アプリ設定・推定
const lists = { running: $('running'), queue: $('waiting'), idle: $('idle') };
const rows = new Map(); // 束ID → 行

let openID = null;      // 操作を開いている束
let drag = null;
let pending = null;     // 確定前の並べ替え
let scheduleOn = null;  // 時間帯の設定(このPCの画面だけが知る)

function category(b) {
  if (b.running > 0) return 'running';
  return b.waiting > 0 ? 'queue' : 'idle';
}
const movable = (b) => category(b) === 'queue' && !b.held;
const jobsOf = (id) => S.snap.jobs.filter((j) => j.bundleId === id);

function etaText(b) {
  if (b.etaEarly && b.etaLate) {
    const a = clock(b.etaEarly), z = clock(b.etaLate);
    return a === z ? t('etaAt', { t: a }) : t('etaRange', { a, b: z });
  }
  if (b.held) return t('etaHeld');
  if (S.snap.paused) return t('etaPaused');
  return b.total ? t('etaMeasuring') : t('etaNoTotal');
}

function countText(b) {
  const parts = [b.total ? t('cntTotal', { done: b.done, total: b.total }) : t('cntDone', { done: b.done })];
  if (b.running > 1) parts.push(t('cntRunning', { n: b.running }));
  if (b.waiting) parts.push(t('cntWaiting', { n: b.waiting }));
  if (b.failed) parts.push(t('cntFailed', { n: b.failed }));
  return parts.join(t('sep'));
}

// サーバーの理由は日本語なので、英語では分類の符号から文にする。
function reasonText(r) {
  if (!r) return '';
  if (lang !== 'ja' && has('r_' + r.code)) return t('r_' + r.code);
  return r.detail;
}
function gateText(gate) {
  if (lang === 'ja' || !gate.reasons?.length) return gate.detail;
  return gate.reasons.map((r) => coded('g_', r.code, r.detail, r.vars)).join('; ');
}

// ---------- 行 ----------

function createRow(id) {
  const li = el('li', 'row');
  li.dataset.id = id;
  const head = el('div', 'row-head');
  const handle = button('', 'btn-plain handle');
  handle.append(icon('M3 5h14v2H3zm0 4h14v2H3zm0 4h14v2H3z'));
  const info = el('div', 'info');
  const name = el('h3', 'name');
  const meta = el('p', 'meta');
  const badges = el('p', 'badges');
  const cls = el('span', 'badge');
  const held = el('span', 'badge badge-warn', t('held'));
  const where = el('span', 'badge');
  badges.append(cls, where, held);
  const reason = el('p', 'reason');
  const why = el('p', 'muted');
  const bar = el('progress');
  const count = el('p', 'count');
  const elapsed = el('p', 'count');
  const eta = el('p', 'eta');
  const tags = el('div', 'line');
  tags.append(badges, meta);
  const status = el('div', 'line');
  status.append(count, elapsed, eta);
  info.append(name, tags, reason, why, bar, status);
  const more = button('', 'btn-plain more', () => toggle(id));
  more.append(icon('M4 8.5a1.5 1.5 0 110 3 1.5 1.5 0 010-3zm6 0a1.5 1.5 0 110 3 1.5 1.5 0 010-3zm6 0a1.5 1.5 0 110 3 1.5 1.5 0 010-3z'));
  more.setAttribute('aria-expanded', 'false');
  head.append(handle, info, more);

  const cancelRun = button(t('cancelBtn'), 'btn-danger', () => askCancel(id));
  const now = button(t('now'), '', () => doNow(id));
  const tonight = button(t('tonight'), '', () => doTonight(id));
  const quick = el('div', 'actions end');
  quick.append(now, tonight, cancelRun);

  const panel = el('div', 'panel');
  panel.id = 'panel-' + id;
  panel.hidden = true;
  more.setAttribute('aria-controls', panel.id);
  const order = el('div', 'group');
  order.setAttribute('role', 'group');
  const orderButtons = el('div', 'actions');
  const top = button(t('toTop'), '', () => step(id, 'top'));
  const up = button(t('up'), '', () => step(id, 'up'));
  const down = button(t('down'), '', () => step(id, 'down'));
  orderButtons.append(top, up, down);
  order.append(el('p', 'group-title', t('order')), orderButtons);
  const prio = el('div', 'group');
  prio.setAttribute('role', 'group');
  const classRow = el('div', 'classes');
  const classButtons = CLASSES.map((label, c) => button(label, '', () => setClass(id, c)));
  classRow.append(...classButtons);
  const auto = button(t('clsAuto'), 'btn-plain', () => resetClass(id));
  prio.append(el('p', 'group-title', t('priority')), classRow, add(el('div', 'actions'), auto));
  const other = el('div', 'actions');
  const hold = button(t('hold'), '', () => setHold(id));
  const cancel = button(t('cancelBtn'), 'btn-danger', () => askCancel(id));
  const compare = button(t('compareBtn'), '', () => { location.hash = '#compare/' + encodeURIComponent(id); });
  other.append(hold, compare, cancel);
  panel.append(order, prio, other);

  li.append(head, quick, panel);
  li.addEventListener('keydown', (e) => {
    if (e.key === 'Escape' && openID === id && !pending && !drag) {
      toggle(id);
      more.focus();
    }
  });
  handle.addEventListener('pointerdown', (e) => startDrag(e, id));
  handle.addEventListener('keydown', (e) => {
    const how = { ArrowUp: 'up', ArrowDown: 'down', Home: 'top' }[e.key];
    if (how) { e.preventDefault(); step(id, how); }
    else if (e.key === 'Escape' && pending) { e.preventDefault(); revert(); }
    else if (e.key === 'Enter' && pending) { e.preventDefault(); commit(); }
  });

  return { li, handle, name, meta, cls, held, where, why, auto, compare, now, tonight, reason, bar, count, elapsed, eta, more, quick, cancelRun, panel, order, top, up, down, classButtons, hold, cancel };
}

function updateRow(r, b) {
  const cat = category(b);
  const off = !S.online;
  const may = canQueue();
  r.li.classList.remove('gone');
  r.li.classList.toggle('movable', may && movable(b));
  r.li.classList.toggle('moved', !!pending && pending.id === b.id);
  setText(r.name, b.label);
  const model = S.models.find((m) => m.name === b.model);
  setText(r.meta, [b.app || t('unknownApp'), b.model + (model && model.state === 'loading' ? t('modelLoading') : '')].join(' ・ '));
  setText(r.cls, SOURCES[b.classSource] + CLASSES[b.class] + (b.pinned ? t('pinned') : ''));
  r.cls.dataset.class = b.class;
  show(r.held, b.held);
  const jobs = jobsOf(b.id);
  const cloud = jobs.some((j) => j.where === 'cloud');
  setText(r.where, t(cloud ? 'whereCloud' : 'whereLocal'));
  r.where.dataset.where = cloud ? 'cloud' : 'local';
  show(r.where, jobs.length > 0);
  setText(r.why, coded('w_', b.whereReasonCode, b.whereReason || ''));
  show(r.why, !!b.whereReason);
  let reason = reasonText(b.reason);
  if (cat === 'running') reason = b.held ? t('heldRunning') : '';
  if (cat === 'idle') reason = t('awaiting');
  setText(r.reason, reason);
  show(r.reason, !!reason);
  show(r.bar, cat === 'running' && b.total > 0);
  if (b.total > 0) {
    r.bar.max = b.total;
    r.bar.value = b.done;
    r.bar.setAttribute('aria-label', t('progressLabel', { label: b.label, done: b.done, total: b.total }));
  }
  setText(r.count, countText(b));
  show(r.elapsed, cat === 'running');
  updateElapsed(r, b.id);
  setText(r.eta, etaText(b));
  show(r.eta, cat !== 'idle');

  r.handle.setAttribute('aria-label', t('dragLabel', { label: b.label }));
  r.more.setAttribute('aria-label', t('moreLabel', { label: b.label }));
  r.cancelRun.setAttribute('aria-label', t('cancelLabel', { label: b.label }));
  // 権限の無い操作は出さない
  show(r.more, may);
  show(r.handle, may);
  show(r.quick, may && (cat === 'running' || movable(b)));
  show(r.cancelRun, cat === 'running');
  show(r.now, cat === 'queue');
  show(r.tonight, cat === 'queue' && (b.class > 0 || b.pinned));
  const otherPending = pending && pending.id !== b.id;
  r.handle.disabled = off || !!otherPending;
  show(r.order, movable(b));
  const can = (how) => !off && !otherPending && movable(b) && !!target(b.id, how);
  r.top.disabled = !can('top');
  r.up.disabled = !can('up');
  r.down.disabled = !can('down');
  const locked = off || !!pending;
  r.classButtons.forEach((btn, c) => {
    btn.setAttribute('aria-pressed', String(c === b.class));
    btn.disabled = locked;
  });
  r.auto.disabled = locked;
  r.now.disabled = locked || (b.pinned && queueIDs()[0] === b.id);
  r.tonight.disabled = locked;
  show(r.compare, isAdmin() && !!S.features?.cloud && b.waiting > 0 && !cloud);
  r.compare.disabled = locked;
  setText(r.hold, b.held ? t('resume') : t('hold'));
  r.hold.disabled = locked;
  show(r.cancel, cat === 'queue');
  r.cancel.disabled = locked;
  r.cancelRun.disabled = locked;
}

function updateElapsed(r, id) {
  if (!S.snap || r.elapsed.hidden) return;
  const started = S.snap.jobs.filter((j) => j.bundleId === id && j.started).map((j) => Date.parse(j.started));
  if (!started.length) return;
  // 接続が切れている間は、最後に分かった時点で止める
  const now = S.online ? Date.now() - S.offset : Date.parse(S.snap.now);
  setText(r.elapsed, t('elapsed', { t: duration((now - Math.min(...started)) / 1000) }));
}

// ---------- 描画 ----------

const frozen = () => openID !== null || drag !== null || pending !== null;
// place は並びを合わせる。動かすと失われるフォーカスは戻す。
function place(list, ids) {
  const focus = document.activeElement;
  ids.forEach((id, i) => {
    const node = rows.get(id).li;
    if (list.children[i] !== node) list.insertBefore(node, list.children[i] || null);
  });
  if (focus && focus !== document.body && focus.isConnected && document.activeElement !== focus) focus.focus({ preventScroll: true });
}

// force は、操作を開いたままでも最新の並びに合わせる(自分で戻した直後など)。
export function render(force) {
  renderNotices();
  const snap = S.snap;
  if (!snap) return;
  show($('loading'), false);
  const hold = frozen() && !force;
  const want = { running: [], queue: [], idle: [] };
  for (const b of snap.bundles) want[category(b)].push(b.id);
  want.queue.sort((a, b) => Number(bundle(a).held) - Number(bundle(b).held));

  for (const b of snap.bundles) {
    let r = rows.get(b.id);
    if (!r) {
      r = createRow(b.id);
      rows.set(b.id, r);
      lists[category(b)].append(r.li);
    }
  }
  const live = new Set(snap.bundles.map((b) => b.id));
  for (const [id, r] of rows) {
    if (live.has(id)) continue;
    if (hold) { markGone(r); continue; }
    r.li.remove();
    rows.delete(id);
  }
  let differs = false;
  if (!hold) {
    for (const key of Object.keys(lists)) place(lists[key], want[key]);
  } else {
    for (const key of Object.keys(lists)) {
      const now = [...lists[key].children].map((n) => n.dataset.id);
      if (!pending && now.join() !== want[key].join()) differs = true;
    }
  }
  for (const b of snap.bundles) updateRow(rows.get(b.id), b);
  show($('changed'), differs);

  const empty = snap.bundles.length === 0 && rows.size === 0;
  show($('all-empty'), empty);
  if (empty) renderEmpty();
  show($('running-empty'), lists.running.children.length === 0);
  setText($('running-empty'), snap.paused ? t('runningPaused') : t('runningEmpty'));
  show($('queue-section'), !empty);
  show($('queue-empty'), lists.queue.children.length === 0);
  show($('idle-section'), lists.idle.children.length > 0);
  const waiting = snap.bundles.filter((b) => category(b) === 'queue').length;
  setText($('queue-title'), waiting ? t('waitingTitleN', { n: waiting }) : t('waitingTitle'));
}

function markGone(r) {
  r.li.classList.add('gone');
  setText(r.reason, t('ended'));
  show(r.reason, true);
  for (const b of r.li.querySelectorAll('button')) if (b !== r.more) b.disabled = true;
}

// ---------- 案内 ----------

// 空の状態からは、次にすることを示す。
function renderEmpty() {
  const box = $('all-empty');
  const noModel = S.models.length === 0;
  const sig = String(noModel) + S.role;
  if (box.dataset.sig === sig) return;
  box.dataset.sig = sig;
  if (noModel) {
    box.replaceChildren(el('strong', '', t('noModels')), el('p', '', t(isAdmin() ? 'noModelsNext' : 'adminOnly')));
    if (isAdmin()) box.append(add(el('div', 'actions'), button(t('setupOpen'), 'btn-primary', () => { location.hash = '#setup'; })));
  } else {
    box.replaceChildren(el('p', '', t('emptyNow')), el('p', '', t('emptyNext')), el('p', '', t('emptyHow')));
  }
}

// 停止条件、起動に失敗したモデル、使えない機能。
function renderNotices() {
  const items = [];
  const gate = S.gate;
  if (gate && (gate.local || gate.background)) {
    items.push({ kind: 'gate', title: t(gate.local ? 'gateLocal' : 'gateBackground'), body: gateText(gate) });
  }
  for (const m of S.models.filter((x) => x.state === 'failed')) {
    items.push({ kind: 'model', title: t('modelFailed', { name: m.name }), body: coded('x_', S.modelErrors?.[m.name], m.lastError || t('unknown')) });
  }
  if (S.setup?.needsRestart) items.push({ kind: 'setup', title: t('restartNeeded'), body: t('restartNeededD') });
  if (S.setup && !S.setup.engineFound && !S.setup.firstRun) items.push({ kind: 'setup', title: t('noEngine'), body: t(isAdmin() ? 'noEngineNext' : 'adminOnly') });
  if (S.setup?.missingModels?.length) items.push({ kind: 'setup', title: t('noFile', { names: S.setup.missingModels.join(', ') }), body: t(isAdmin() ? 'noFileNext' : 'adminOnly') });
  if (S.features?.store === 'memory') items.push({ kind: 'info', title: t('featureProblem'), body: t('memoryStore') });
  if (S.features?.problems?.length) items.push({ kind: 'info', title: t('featureProblem'), body: (S.features.issues?.map((i) => coded('p_', i.code, i.detail)) || S.features.problems).join(' / ') });
  const box = $('problems');
  show(box, items.length > 0);
  const sig = JSON.stringify(items) + S.role;
  if (box.dataset.sig === sig) return;
  box.dataset.sig = sig;
  box.replaceChildren(...items.map((i) => {
    if (i.kind === 'model') {
      const link = isAdmin() ? add(el('div', 'actions'), button(t('openModels'), '', () => { location.hash = '#models'; })) : null;
      return add(el('li'), issue(i.title, i.body, t('safeModel'), t('nextModel'), link));
    }
    const open = i.kind === 'setup' && isAdmin() ? add(el('div', 'actions'), button(t('setupOpen'), '', () => { location.hash = '#setup'; })) : null;
    return add(el('li', 'notice notice-warn stack'), el('strong', '', i.title), el('p', '', i.body), open);
  }));
}

export function renderGPU(g) {
  const ok = !!(g && g.available);
  show($('gpu-values'), ok);
  show($('gpu-note'), !ok);
  if (!ok) { setText($('gpu-note'), g ? t('gpuNone') : t('gpuLoading')); return; }
  const gb = (mb) => (mb / 1024).toFixed(1);
  setText($('gpu-util'), g.util === undefined ? t('na') : g.util + '%');
  setText($('gpu-mem'), g.memUsedMB === undefined || g.memTotalMB === undefined ? t('na') : `${gb(g.memUsedMB)} / ${gb(g.memTotalMB)} GB`);
  setText($('gpu-temp'), g.tempC === undefined ? t('na') : g.tempC + '℃');
}

export function renderCost() {
  const c = S.cost;
  show($('cost'), !!c && !!S.features?.cloud);
  if (!c) return;
  const vars = { spent: money(c.spent, c.currency), limit: money(c.limit, c.currency) };
  setText($('cost-value'), t(c.limit > 0 ? 'costOf' : 'costNoLimit', vars));
  setText($('cost-unknown'), c.unknown ? t('costUnknown', { n: c.unknown }) : '');
  show($('cost-unknown'), !!c.unknown);
}

export function tick() {
  if (S.snap) for (const [id, r] of rows) updateElapsed(r, id);
}
const failOp = (r) => { fail(r); if (r.status === 404 || r.status === 409) S.refresh(); };

// 束の操作。版が古いだけなら、取り直して1回だけやり直す。
async function bundleOp(id, action, body) {
  const send = () => api(`bundles/${encodeURIComponent(id)}/${action}`, { version: S.snap.version, ...body });
  let r = await send();
  if (r.status === 409) {
    await S.refresh();
    if (bundle(id)) r = await send();
  }
  if (r.ok) S.apply(r.data);
  else failOp(r);
  return r.ok;
}

let lastRow = null; // 最後に操作した行
document.querySelector('main').addEventListener('focusin', (e) => { lastRow = e.target.closest('.row') || lastRow; });
setFocusFallback(() => { if (lastRow && lastRow.isConnected) lastRow.querySelector('.more').focus({ preventScroll: true }); });

function toggle(id) {
  if (pending) { announce(t('decideFirst')); return; }
  openID = openID === id ? null : id;
  for (const [key, r] of rows) {
    const open = key === openID;
    r.panel.hidden = !open;
    r.li.classList.toggle('open', open);
    r.more.setAttribute('aria-expanded', String(open));
  }
  render();
}

// 自分の操作の後は、開いたままでも最新の並びにして、その行を見えるようにする。
function follow(id) {
  render(true);
  rows.get(id)?.li.scrollIntoView({ block: 'nearest' });
}

async function setClass(id, c, done) {
  const b = bundle(id);
  if (!b || (b.class === c && !done)) return false;
  const before = { class: b.class, pinned: b.pinned };
  const label = b.label;
  if (!await bundleOp(id, 'priority', { class: c })) return false;
  follow(id);
  toast(done || t('classDone', { label, cls: CLASSES[c] }), async () => {
    const ok = before.pinned
      ? await bundleOp(id, 'move', { top: true })
      : await bundleOp(id, 'priority', { class: before.class });
    if (ok) toast(t('classBack', { label, cls: CLASSES[before.class] }));
  });
  return true;
}

async function resetClass(id) {
  const b = bundle(id);
  if (!b) return;
  const before = { class: b.class, pinned: b.pinned };
  const label = b.label;
  if (!await bundleOp(id, 'priority', { class: 'auto' })) return;
  follow(id);
  toast(t('autoDone', { label }), async () => {
    const ok = before.pinned
      ? await bundleOp(id, 'move', { top: true })
      : await bundleOp(id, 'priority', { class: before.class });
    if (ok) toast(t('classBack', { label, cls: CLASSES[before.class] }));
  });
}

async function doNow(id) {
  const b = bundle(id);
  if (!b) return;
  const origin = originOf(id);
  const label = b.label;
  if (!await bundleOp(id, 'move', { top: true })) return;
  follow(id);
  toast(t('nowDone', { label }), () => undoMove(id, origin, label));
}

async function doTonight(id) {
  const b = bundle(id);
  if (!b) return;
  if (isAdmin()) {
    const r = await api('settings');
    scheduleOn = r.ok ? !!r.data.schedule?.enabled : null;
  }
  await setClass(id, 0, t(scheduleOn === false ? 'tonightNoSchedule' : 'tonightDone', { label: b.label }));
}

async function setHold(id) {
  const b = bundle(id);
  if (!b) return;
  const held = !b.held;
  const label = b.label;
  if (await bundleOp(id, 'hold', { held })) {
    follow(id);
    toast(t(held ? 'holdDone' : 'unholdDone', { label }), () => bundleOp(id, 'hold', { held: !held }));
  }
}

export async function setPaused(paused, undoable) {
  const r = await api('pause', { paused });
  if (!r.ok) { failOp(r); return; }
  S.apply(r.data);
  if (undoable) toast(t(paused ? 'pausedDone' : 'resumedDone'), () => setPaused(!paused, false));
}

function askCancel(id) {
  const b = bundle(id);
  if (!b) return;
  const label = b.label;
  const running = S.snap.jobs.filter((j) => j.bundleId === id && j.state === 'running');
  const all = async () => { if (await bundleOp(id, 'cancel', {})) toast(t('cancelDone', { label })); };
  const choices = [];
  let text = t('cancelWaiting', { n: b.waiting });
  if (running.length) {
    text = b.waiting ? t('cancelBoth', { r: running.length, w: b.waiting }) : t('cancelRunningOnly', { r: running.length });
    if (b.waiting) {
      choices.push([t('onlyRunning', { n: running.length }), 'btn-danger', async () => {
        for (const j of running) {
          const r = await api(`jobs/${encodeURIComponent(j.id)}/cancel`, {});
          if (!r.ok) { failOp(r); return; }
          S.apply(r.data);
        }
        toast(t('cancelRunDone', { label }));
      }]);
    }
  }
  choices.push([t(b.waiting && running.length ? 'cancelAll' : 'cancelDo'), 'btn-solid-danger', all]);
  ask(t('cancelTitle', { label }), text + t('irreversible'), choices);
}

// ---------- 並べ替え ----------

const queueIDs = () => [...lists.queue.children].map((n) => n.dataset.id).filter((id) => { const b = bundle(id); return b && movable(b); });

// place は「others の index 番目に置く」を API の指定に直す。なるべく優先度を変えない相手を選ぶ。
function placeAt(b, others, index) {
  const next = others[index] && bundle(others[index]);
  const prev = others[index - 1] && bundle(others[index - 1]);
  if (next && next.class === b.class) return { before: next.id };
  if (prev && prev.class === b.class) return { after: prev.id };
  if (next) return { before: next.id };
  return prev ? { after: prev.id } : null;
}

// target は1回の操作の移動先。動かせなければ null。
function target(id, how) {
  const ids = queueIDs();
  const i = ids.indexOf(id);
  const b = bundle(id);
  if (i < 0 || !b) return null;
  if (how === 'top') return i === 0 && b.pinned ? null : { top: true, index: 0 };
  const index = how === 'up' ? i - 1 : i + 1;
  if (index < 0 || index >= ids.length) return null;
  const others = ids.filter((x) => x !== id);
  const m = how === 'up' ? { before: others[index] } : { after: others[index - 1] };
  return { ...m, index };
}

function step(id, how) {
  if (!S.online || drag || (pending && pending.id !== id)) return;
  const m = target(id, how);
  if (m) propose(id, m);
  else announce(t('noFurther'));
}

function arrange(id, index) {
  const ids = queueIDs().filter((x) => x !== id);
  ids.splice(index, 0, id);
  const rest = [...lists.queue.children].map((n) => n.dataset.id).filter((x) => !ids.includes(x));
  place(lists.queue, ids.concat(rest));
}

function originOf(id) {
  const ids = queueIDs();
  const i = ids.indexOf(id);
  const b = bundle(id);
  return { class: b.class, pinned: b.pinned, prev: ids[i - 1] || '', next: ids[i + 1] || '', index: i };
}

// 指定は before, after, top のうち1つだけ。
const moveBody = (p) => (p.top ? { top: true } : p.after ? { after: p.after } : { before: p.before });

function propose(id, m) {
  const b = bundle(id);
  if (!pending) {
    const ids = queueIDs();
    pending = { id, origin: originOf(id), focus: document.activeElement };
    closeToast();
  }
  Object.assign(pending, { before: m.before || '', after: m.after || '', top: !!m.top, index: m.index, note: '' });
  arrange(id, m.index);
  // 元の位置に戻ったら確定するものはない
  if (!m.top && m.index === pending.origin.index) { revert(); return; }
  announce(t('movedTo', { label: b.label, i: m.index + 1, n: queueIDs().length }));
  render();
  if (pending.focus && pending.focus.disabled) rows.get(id).handle.focus({ preventScroll: true });
  renderPreview(null);
  preview();
}

async function preview() {
  const p = pending;
  const seq = (p.seq = (p.seq || 0) + 1);
  p.version = S.snap.version;
  p.asked = Date.now();
  const r = await api(`bundles/${encodeURIComponent(p.id)}/preview`, moveBody(p));
  if (pending !== p || p.seq !== seq) return;
  if (!r.ok) { revert(); failOp(r); return; }
  renderPreview(r.data.impacts);
}

function renderPreview(impacts) {
  const b = bundle(pending.id);
  const where = pending.top ? t('toFirst') : t('toNth', { i: pending.index + 1 });
  setText($('preview-title'), `${where}: ${b.label}`);
  const other = bundle(pending.after || pending.before);
  const next = pending.top ? 3 : other?.class ?? b.class;
  const notes = [pending.note];
  if (next !== b.class) notes.push(t('classChange', { a: CLASSES[b.class], b: CLASSES[next] }));
  if (!impacts) notes.push(t('impactCalc'));
  else if (!impacts.length) notes.push(t('impactNone'));
  else notes.push(t('impactHead'));
  setText($('preview-note'), notes.filter(Boolean).join(' '));
  const items = (impacts || [])
    .map((i) => ({ b: bundle(i.bundleId), s: i.deltaNs / 1e9 }))
    .filter((i) => i.b)
    .sort((a, z) => (z.b.id === pending.id) - (a.b.id === pending.id) || Math.abs(z.s) - Math.abs(a.s));
  $('preview-list').replaceChildren(...items.map((i) => {
    const li = el('li');
    const text = Math.abs(i.s) < 30 ? t('impactSame') : i.s < 0 ? t('impactSooner', { t: duration(-i.s) }) : t('impactLater', { t: duration(i.s) });
    li.append(el('span', '', i.b.label), el('span', '', text));
    return li;
  }));
  show($('preview'), true);
  $('preview-commit').disabled = !impacts;
  fit();
  const row = rows.get(pending.id).li;
  if (row.getBoundingClientRect().bottom > document.querySelector('.dock').getBoundingClientRect().top) row.scrollIntoView({ block: 'start' });
}

// 確定前に状況が変わった場合。
function checkPending() {
  const b = bundle(pending.id);
  const other = pending.before || pending.after;
  if (!b || !movable(b) || (other && !bundle(other))) {
    revert();
    toast(t('moveCancelled'), null, true);
  } else if (S.snap.version !== pending.version && Date.now() - pending.asked > 2000) {
    preview();
  }
}

function endPending() {
  const p = pending;
  pending = null;
  show($('preview'), false);
  fit();
  render(true);
  const r = rows.get(p.id);
  if (r && (document.activeElement === document.body || $('preview').contains(document.activeElement))) {
    (p.focus && p.focus.isConnected && !p.focus.disabled && p.focus.offsetParent ? p.focus : r.more).focus({ preventScroll: true });
  }
}

function revert() {
  if (!pending) return;
  endPending();
  announce(t('revert'));
}

async function commit() {
  const p = pending;
  if (!p || $('preview-commit').disabled) return;
  $('preview-commit').disabled = true;
  const r = await api(`bundles/${encodeURIComponent(p.id)}/move`, { version: S.snap.version, ...moveBody(p) });
  if (pending !== p) return;
  if (r.status === 409) {
    // 勝手に確定せず、計算し直して確認してもらう
    p.note = t('moveRecalc');
    await S.refresh();
    if (pending === p) { renderPreview(null); preview(); }
    return;
  }
  if (!r.ok) { revert(); failOp(r); return; }
  const label = bundle(p.id).label;
  pending = null;
  openID = null;
  for (const row of rows.values()) { row.li.classList.remove('open'); row.panel.hidden = true; row.more.setAttribute('aria-expanded', 'false'); }
  show($('preview'), false);
  S.apply(r.data);
  render();
  rows.get(p.id)?.more.focus({ preventScroll: true });
  toast(t('moveDone', { label }), () => undoMove(p.id, p.origin, label));
}

async function undoMove(id, origin, label) {
  const b = bundle(id);
  if (!b) return;
  // 元の隣が今も同じ条件なら、その隣に戻す
  const near = (x, pinned, cls) => { const o = x && bundle(x); return o && o.pinned === pinned && (pinned || o.class === cls) ? o.id : ''; };
  let ok = true;
  if (origin.pinned) {
    const n = near(origin.next, true), p = near(origin.prev, true);
    ok = await bundleOp(id, 'move', n ? { before: n } : p ? { after: p } : { top: true });
  } else {
    if (b.class !== origin.class || b.pinned) ok = await bundleOp(id, 'priority', { class: origin.class });
    const n = near(origin.next, false, origin.class), p = near(origin.prev, false, origin.class);
    if (ok && (n || p)) ok = await bundleOp(id, 'move', n ? { before: n } : { after: p });
  }
  if (ok) toast(t('moveUndone', { label }));
}

$('preview-revert').addEventListener('click', revert);
$('preview-commit').addEventListener('click', commit);

function startDrag(e, id) {
  if (e.button !== 0 || !S.online || !canQueue() || (pending && pending.id !== id)) return;
  e.preventDefault();
  e.currentTarget.focus({ preventScroll: true });
  drag = { id, y: e.clientY, pointer: e.pointerId, moved: false, order: queueIDs() };
  drag.index = drag.order.indexOf(id);
  drag.from = drag.index;
  window.addEventListener('pointermove', moveDrag);
  window.addEventListener('pointerup', dropDrag);
  window.addEventListener('pointercancel', cancelDrag);
  window.addEventListener('keydown', escDrag);
}

// つまんだ行は DOM から外さず、周りの行を入れ替える(ポインターを失わないため)。
function moveDrag(e) {
  if (e.pointerId !== drag.pointer || (!drag.moved && Math.abs(e.clientY - drag.y) < 8)) return;
  drag.moved = true;
  const node = rows.get(drag.id).li;
  node.classList.add('dragging');
  if (e.clientY < 64) window.scrollBy(0, -16);
  else if (e.clientY > window.innerHeight - 64) window.scrollBy(0, 16);
  const others = queueIDs().filter((x) => x !== drag.id);
  const index = others.filter((x) => {
    const r = rows.get(x).li.getBoundingClientRect();
    return r.top + r.height / 2 < e.clientY;
  }).length;
  drag.index = index;
  let next = node;
  for (const x of others.slice(0, index).reverse()) {
    const n = rows.get(x).li;
    if (next.previousSibling !== n) lists.queue.insertBefore(n, next);
    next = n;
  }
  let prev = node;
  for (const x of others.slice(index)) {
    const n = rows.get(x).li;
    if (prev.nextSibling !== n) lists.queue.insertBefore(n, prev.nextSibling);
    prev = n;
  }
}

function endDrag(drop) {
  const d = drag;
  drag = null;
  window.removeEventListener('pointermove', moveDrag);
  window.removeEventListener('pointerup', dropDrag);
  window.removeEventListener('pointercancel', cancelDrag);
  window.removeEventListener('keydown', escDrag);
  rows.get(d.id)?.li.classList.remove('dragging');
  const b = bundle(d.id);
  // いったん、つまむ前の並びに戻してから移動先を決める
  if (b) arrange(d.id, d.from);
  if (drop && d.moved && b && movable(b)) {
    const others = queueIDs().filter((x) => x !== d.id);
    const start = pending ? pending.origin.index : d.from;
    if (d.index === start) {
      if (pending) { revert(); return; }
    } else {
      const m = placeAt(b, others, d.index);
      if (m) { propose(d.id, { ...m, index: d.index }); return; }
      announce(t('noFurther'));
    }
  }
  render();
}
const dropDrag = (e) => { if (e.pointerId === drag.pointer) endDrag(true); };
const cancelDrag = () => endDrag(false);
const escDrag = (e) => { if (e.key === 'Escape') endDrag(false); };


// 接続が切れたら、途中の操作は確定せずに戻す。
export function onDisconnect() {
  if (drag) endDrag(false);
  if (pending) revert();
}

export function onState() {
  if (pending) checkPending();
}
