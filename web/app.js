// 入口。接続、上部の表示、画面の切り替え。
import { t, lang } from './i18n.js';
import { $, el, icon, setText, show, request, initUI, fit } from './ui.js';
import { S, canQueue } from './store.js';
import * as queue from './queue.js';
import * as models from './models.js';
import * as setup from './setup.js';
import * as history_ from './history.js';
import * as settings from './settings.js';
import * as compare from './compare.js';
import * as phone from './phone.js';

const STALE_MS = 25000; // 接続維持の信号は10秒ごと
const VIEWS = { queue: null, models, setup, history: history_, settings, compare };
const NAV = [
  ['queue', 'navQueue', 'M3 3h14v3H3zm0 5.5h11v3H3zM3 14h8v3H3z'],
  ['models', 'navModels', 'M10 2l7 4v8l-7 4-7-4V6zm0 2.3L5.9 6.7 10 9l4.1-2.3zM5 8.4v4.4l4 2.3v-4.4zm10 0l-4 2.3v4.4l4-2.3z'],
  ['history', 'navHistory', 'M3 10h3v7H3zm5.5-7h3v14h-3zM14 7h3v10h-3z'],
  ['settings', 'navSettings', 'M3 5h7V3h2v6h-2V7H3zm11 0h3v2h-3zM3 13h3v-2h2v6H6v-2H3zm7 0h7v2h-7z'],
];

// 登録用のコードは、読んだらすぐにアドレス欄と履歴から消す。
function takePairCode() {
  const m = /^#pair=(.*)$/.exec(location.hash);
  if (!m) return null;
  history.replaceState(null, '', location.pathname);
  try { return decodeURIComponent(m[1]); } catch { return m[1]; }
}

// ---------- 状態の反映 ----------

let fresh = true; // 接続し直した直後は、版の大小を比べない(本体の再起動で戻るため)
let roleSeen = '';
let welcomed = false; // 初回の準備へは1回だけ案内する

S.apply = (data) => {
  const s = data.snapshot;
  if (!fresh && S.snap && s.version < S.snap.version) return;
  fresh = false;
  S.snap = s;
  S.models = data.models || [];
  S.gate = data.gate || (s.gate && { local: s.gate.localStopped, background: s.gate.backgroundStopped, detail: s.gate.detail }) || null;
  S.cost = data.cost || null;
  S.features = data.features || null;
  S.setup = data.setup || null;
  S.modelErrors = data.modelErrors || {};
  S.role = data.viewer?.role || 'admin';
  S.device = data.viewer?.device || '';
  S.offset = Date.now() - Date.parse(s.now);
  S.lastDataAt = Date.now();
  queue.onState();
  if (!welcomed) {
    welcomed = true;
    if (data.setup?.firstRun && S.role === 'admin' && !location.hash) location.hash = '#setup';
  }
  renderAll();
  if (roleSeen !== S.role) { roleSeen = S.role; route(); }
  else VIEWS[S.view]?.onState?.();
};
S.refresh = async () => {
  const r = await request('/admin/api/state');
  if (r.ok) S.apply(r.data);
};

function renderAll() {
  renderHeader();
  queue.renderCost();
  queue.render();
}

function renderHeader() {
  const status = $('status');
  const snap = S.snap;
  let state = 'idle', text = t('stIdle');
  if (!S.online) { state = 'offline'; text = t(snap ? 'stOffline' : 'stConnecting'); }
  else if (snap.paused) { state = 'paused'; text = t('stPaused'); }
  else if (snap.jobs.some((j) => j.state === 'running')) { state = 'busy'; text = t('stBusy'); }
  else if (snap.jobs.length) { text = t('stWaiting'); }
  status.dataset.state = state;
  setText(status, text);
  const pause = $('pause');
  pause.disabled = !S.online;
  setText(pause, snap && snap.paused ? t('resume') : t('pause'));
  show(pause, canQueue());
  show($('viewonly'), S.role === 'view');

  show($('offline'), !S.online && S.lastMessage !== 0);
  if (!S.online) {
    setText($('offline'), S.lastDataAt
      ? t('offlineStale', { time: new Date(S.lastDataAt).toLocaleTimeString(lang === 'ja' ? 'ja-JP' : 'en-US') })
      : t('offlineNever'));
  }
}

// ---------- 接続 ----------

let source = null;
let retry = 0;
let delay = 1000;
let stopped = false; // 未登録の端末では接続しない

function alive() {
  S.lastMessage = Date.now();
  delay = 1000;
  if (!S.online && S.snap) { S.online = true; renderAll(); }
}

function connect() {
  clearTimeout(retry);
  retry = 0;
  if (source) source.close();
  if (stopped) return;
  fresh = true;
  // 裏に回った画面は、GPUの測定を頼まない
  const es = new EventSource('/admin/api/events' + (document.hidden ? '?gpu=0' : ''));
  source = es;
  es.openedAt = Date.now();
  es.addEventListener('state', (e) => {
    S.lastMessage = Date.now();
    delay = 1000;
    const back = !S.online;
    S.online = true;
    S.apply(JSON.parse(e.data));
    if (back) { renderAll(); VIEWS[S.view]?.onState?.(); }
  });
  es.addEventListener('gpu', (e) => { alive(); queue.renderGPU(JSON.parse(e.data)); });
  es.addEventListener('ping', alive);
  es.onerror = () => { if (source === es) disconnect(); };
}

async function disconnect() {
  source.close();
  source = null;
  S.online = false;
  S.lastMessage = S.lastMessage || Date.now();
  queue.onDisconnect();
  queue.renderGPU({ available: false });
  renderAll();
  retry = setTimeout(connect, delay);
  delay = Math.min(delay * 2, 5000);
  const r = await request('/admin/api/state');
  if (r.status === 401) startPairing('');
}

function startPairing(code) {
  stopped = true;
  clearTimeout(retry);
  if (source) { source.close(); source = null; }
  for (const v of document.querySelectorAll('.view')) show(v, v.id === 'view-pair');
  for (const id of ['nav', 'offline', 'status', 'viewonly', 'pause']) show($(id), false);
  phone.pair($('view-pair'), code);
}

setInterval(() => {
  if (source && Date.now() - Math.max(S.lastMessage, source.openedAt) > STALE_MS) disconnect();
  queue.tick();
}, 1000);
document.addEventListener('visibilitychange', () => { if (source) connect(); });

// ---------- 画面の切り替え ----------

function route() {
  if (stopped) return;
  const [name, arg] = location.hash.slice(1).split('/');
  const view = name in VIEWS && (name !== 'compare' || arg) ? name : 'queue';
  const changed = view !== S.view;
  S.view = view;
  for (const v of document.querySelectorAll('.view')) show(v, v.id === 'view-' + view);
  for (const a of $('nav').children) {
    if (a.dataset.view === (view === 'compare' ? 'queue' : view === 'setup' ? 'models' : view)) a.setAttribute('aria-current', 'page');
    else a.removeAttribute('aria-current');
  }
  VIEWS[view]?.show?.($('view-' + view), arg && decodeURIComponent(arg));
  if (changed) window.scrollTo(0, 0);
  fit();
}

// ---------- 開始 ----------

const code = takePairCode();
document.documentElement.lang = lang;
for (const e of document.querySelectorAll('[data-i18n]')) e.textContent = t(e.dataset.i18n);
for (const e of document.querySelectorAll('[data-i18n-label]')) e.setAttribute('aria-label', t(e.dataset.i18nLabel));
$('nav').append(...NAV.map(([view, key, path]) => {
  const a = el('a', 'nav-item');
  a.href = '#' + view;
  a.dataset.view = view;
  a.append(icon(path), el('span', '', t(key)));
  return a;
}));
initUI();
$('pause').addEventListener('click', () => queue.setPaused(!S.snap.paused, true));
window.addEventListener('hashchange', () => {
  const c = takePairCode();
  if (c !== null) startPairing(c);
  else route();
});

if ('serviceWorker' in navigator) navigator.serviceWorker.register('sw.js').catch(() => { /* 無くても画面は使える */ });

if (code !== null) startPairing(code);
else { route(); connect(); }
