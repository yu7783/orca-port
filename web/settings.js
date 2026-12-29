// 設定の画面。下書きを持ち、変えた項目だけを保存する。
import { t, lang, setLang } from './i18n.js';
import { el, add, button, command, field, check, select, input, ask, api, request, errorText, toast } from './ui.js';
import { S, isAdmin } from './store.js';
import * as devices from './devices.js';
import * as phone from './phone.js';

let root = null;
let orig = null;   // サーバーの現在値
let draft = null;
let providers = [];
let appKeys = {};  // アプリ名 → 鍵が有効か(発行していなければ無い)
let issued = null; // いま発行した鍵。画面を離れるか、次の操作で消す
let errors = {};   // 項目の経路 → 理由
let message = '';  // 保存できなかった理由
let conflict = false;
let bar = null;
let phonePanel = null;
let saving = false;

const clone = (v) => JSON.parse(JSON.stringify(v));
const changed = () => (orig && draft ? Object.keys(draft).filter((k) => k !== 'version' && k !== 'restartRequired' && JSON.stringify(draft[k]) !== JSON.stringify(orig[k])) : []);

export function show(container) {
  root = container;
  issued = null;
  if (!isAdmin()) { draw(); return; }
  if (changed().length) { draw(); return; } // 保存前の変更は残す
  load();
}

async function load() {
  if (!orig) draw();
  const [s, p] = await Promise.all([api('settings'), api('cloud/providers'), loadKeys()]);
  if (!s.ok) { message = errorText(s); orig = draft = null; draw(); return; }
  adopt(s.data);
  providers = p.ok ? p.data.providers : [];
  draw();
}

async function loadKeys() {
  const r = await request('/auth/admin/apps');
  appKeys = r.ok && Array.isArray(r.data) ? Object.fromEntries(r.data.map((a) => [a.id, a.active])) : {};
}

async function issueKey(app) {
  if (appKeys[app] && !await ask(t('keyAgainTitle'), t('keyAgainText', { app }), [[t('keyAgain'), 'btn-primary']])) return;
  const r = await request(`/auth/admin/apps/${encodeURIComponent(app)}/key`, {});
  if (!r.ok) { toast(errorText(r), null, true); return; }
  issued = { app, key: r.data.key };
  await loadKeys();
  draw();
}

async function revokeKey(app) {
  if (!await ask(t('keyRevokeTitle', { app }), t('keyRevokeText'), [[t('revoke'), 'btn-solid-danger']])) return;
  const r = await request(`/auth/admin/apps/${encodeURIComponent(app)}/revoke`, {});
  if (!r.ok) { toast(errorText(r), null, true); return; }
  issued = null;
  await loadKeys();
  draw();
}

// keyPanel は外部への送信に要る鍵の発行。許可していないアプリには、鍵がある時だけ出す。
function keyPanel(a) {
  const active = appKeys[a.app];
  if (!a.allowExternal && !active) return null;
  const fresh = issued && issued.app === a.app;
  return add(el('div', 'field'), el('p', 'field-label', t('appKey')),
    el('p', active ? 'muted' : 'error-text', t(active ? 'keyActive' : 'keyMissing')),
    fresh && command(issued.key), fresh && el('p', '', t('keyOnce')),
    add(el('div', 'actions'), button(t(active ? 'keyAgain' : 'keyIssue'), active ? '' : 'btn-primary', () => issueKey(a.app)),
      active && button(t('revoke'), 'btn-danger', () => revokeKey(a.app))));
}

function adopt(data) {
  const v = clone(data);
  delete v.gameMode.suggestion;
  v.apps = v.apps || [];
  v.aliases = v.aliases || {};
  v.schedule.background = v.schedule.background || [];
  v.gameMode.apps = v.gameMode.apps || [];
  orig = v;
  draft = clone(v);
  draft.suggestion = undefined;
  suggestion = data.gameMode.suggestion || [];
  errors = {};
  message = '';
  conflict = false;
}
let suggestion = [];

const providerNames = () => providers.filter((p) => p.registered).map((p) => p.name).join(', ') || t('unregistered');

// ---------- 部品 ----------

// keyed は項目の経路を付ける。再起動の印と、保存に失敗した理由を出す。
function keyed(path, node) {
  node.dataset.key = path;
  if (orig.restartRequired?.some((k) => k === path || path.startsWith(k + '.'))) node.append(el('p', 'badges')), node.lastChild.append(el('span', 'badge', t('restart')));
  if (errors[path]) {
    node.append(el('p', 'error-text', lang === 'ja' ? errors[path] : t('e_field')));
    node.querySelector('input, select, textarea')?.setAttribute('aria-invalid', 'true');
  }
  return node;
}

const toggle = (path, key, obj, prop, guard, redraw) => keyed(path, check(t(key), t(key + 'D'), obj[prop], async (on, box) => {
  if (on && guard && !await guard()) { box.checked = false; return; }
  obj[prop] = on;
  touch();
  if (redraw) { // 続きの項目が変わるもの。描き直しても操作していた所に戻す
    draw();
    root.querySelector(`[data-key="${path}"] input`)?.focus();
  }
}));

const numberField = (path, key, obj, prop, optional, unit) => {
  const i = input('number', obj[prop] ?? '', (v) => {
    if (v === '') { if (optional) obj[prop] = null; } else obj[prop] = Number(v);
    touch();
  });
  i.min = '0';
  i.step = 'any';
  i.inputMode = 'decimal';
  return keyed(path, field(unit ? `${t(key)} (${unit})` : t(key), t(key + 'D'), i));
};

const section = (title, ...kids) => add(el('section', 'card stack'), el('h3', '', t(title)), ...kids);

function stops() {
  const g = draft.gameMode, th = draft.thermal, sc = draft.schedule;
  const apps = el('textarea', 'input');
  apps.rows = 3;
  apps.value = g.apps.join('\n');
  apps.addEventListener('input', () => { g.apps = apps.value.split('\n').map((x) => x.trim()).filter(Boolean); touch(); });
  const more = suggestion.filter((x) => !g.apps.includes(x));
  const suggest = more.length && add(el('div', 'actions'), el('span', 'muted', t('gmSuggest')), ...more.map((x) => button(`+ ${x}`, '', () => { g.apps = [...g.apps, x]; draw(); })));

  const windows = sc.background.map((w, i) => {
    const days = add(el('div', 'days'), ...[0, 1, 2, 3, 4, 5, 6].map((d) => {
      const b = button(t('d' + d), '', () => {
        const on = !w.days.includes(d);
        w.days = on ? [...w.days, d].sort() : w.days.filter((x) => x !== d);
        b.setAttribute('aria-pressed', String(on));
        touch();
      });
      b.setAttribute('aria-pressed', String((w.days || []).includes(d)));
      return b;
    }));
    w.days = w.days || [];
    const time = (key) => {
      const x = input('time', w[key], (v) => { w[key] = v; touch(); });
      return field(t(key), '', x);
    };
    return keyed(`schedule.background.${i}`, add(el('fieldset', 'window stack'), el('legend', 'group-title', t('schDays')), days,
      add(el('div', 'pair'), time('from'), time('to')),
      add(el('div', 'actions end'), button(t('remove'), 'btn-danger', () => { sc.background.splice(i, 1); draw(); }))));
  });

  return section('sStop',
    toggle('gameMode.enabled', 'gmEnabled', g, 'enabled'),
    keyed('gameMode.apps', field(t('gmApps'), t('gmAppsD'), apps)), suggest,
    numberField('gameMode.graceSeconds', 'gmGrace', g, 'graceSeconds'),
    toggle('schedule.enabled', 'schEnabled', sc, 'enabled'),
    keyed('schedule.background', add(el('div', 'stack'), ...windows,
      add(el('div', 'actions'), button(t('addWindow'), '', () => { sc.background.push({ days: [], from: '23:00', to: '07:00' }); draw(); })))),
    toggle('thermal.enabled', 'thEnabled', th, 'enabled'),
    add(el('div', 'pair'), numberField('thermal.stopC', 'thStop', th, 'stopC'), numberField('thermal.resumeC', 'thResume', th, 'resumeC')));
}

function power() {
  const names = S.models.map((m) => m.name);
  const options = (cur) => [...new Set([...names, cur].filter(Boolean))].map((n) => [n, n]);
  const def = select(options(draft.defaultModel), draft.defaultModel, (v) => { draft.defaultModel = v; touch(); });
  const rows = Object.entries(draft.aliases).map(([alias, target]) => {
    const s = select(options(target), target, (v) => { draft.aliases[alias] = v; touch(); });
    s.setAttribute('aria-label', `${t('aliasTarget')}: ${alias}`);
    return add(el('div', 'alias'), el('strong', '', alias), s, button(t('remove'), 'btn-danger', () => { delete draft.aliases[alias]; draw(); }));
  });
  const name = input('text', '');
  const target = select(options(''), names[0] || '');
  const addRow = add(el('div', 'alias'), field(t('aliasName'), '', name), field(t('aliasTarget'), '', target),
    button(t('add'), '', () => {
      const n = name.value.trim();
      if (!n || !target.value) { name.focus(); return; }
      draft.aliases = { ...draft.aliases, [n]: target.value };
      draw();
    }));
  return section('sPower',
    toggle('keepAwake', 'keepAwake', draft, 'keepAwake'),
    numberField('idleUnloadMinutes', 'idleUnload', draft, 'idleUnloadMinutes'),
    keyed('defaultModel', field(t('defaultModel'), t('defaultModelD'), def)),
    keyed('aliases', add(el('fieldset', 'stack'), el('legend', 'field-label', t('aliases')), el('p', 'muted', t('aliasesD')), ...rows, addRow)));
}

function cloud() {
  const c = draft.cloud;
  const policy = select([['saving', t('saving')], ['fast', t('fast')], ['quality', t('quality')]], c.policy, (v) => { c.policy = v; touch(); });
  const keys = providers.filter((p) => !p.registered);
  return section('sCloud',
    toggle('cloud.enabled', 'cloudEnabled', c, 'enabled', () => ask(t('extTitle'), t('extCloud', { to: providerNames() }), [[t('extAllow'), 'btn-primary']])),
    keys.length && add(el('div', 'stack'), el('p', 'muted', t('keysNote')), ...keys.map((p) => command(p.command || `orcaport key set ${p.name}`))),
    keyed('cloud.policy', field(t('policy'), t('policyD'), policy)),
    numberField('cloud.monthlyLimit', 'monthlyLimit', c, 'monthlyLimit', false, c.currency),
    toggle('cloud.batchDiscount', 'batch', c, 'batchDiscount'));
}

function apps() {
  const cards = draft.apps.map((a, i) => {
    const cls = select([['auto', t('auto')], ['background', t('cls0')], ['normal', t('cls1')], ['interactive', t('cls2')]], a.class, (v) => { a.class = v; touch(); });
    const guard = () => ask(t('extTitle'), t('extApp', { app: a.app, to: providerNames() }), [[t('extAllow'), 'btn-primary']]);
    return keyed(`apps.${i}`, add(el('div', 'subcard stack'), el('h4', 'name', a.app),
      keyed(`apps.${i}.class`, field(t('appClass'), t('appClassD'), cls)),
      toggle(`apps.${i}.allowExternal`, 'allowExternal', a, 'allowExternal', guard, true),
      keyPanel(a),
      toggle(`apps.${i}.allowAutoRoute`, 'allowRoute', a, 'allowAutoRoute', guard),
      toggle(`apps.${i}.rpac`, 'rpac', a, 'rpac'),
      numberField(`apps.${i}.monthlyLimit`, 'appLimit', a, 'monthlyLimit', true, draft.cloud.currency)));
  });
  const s = section('sApps', cards.length ? keyed('apps', add(el('div', 'subcards'), ...cards)) : el('p', 'muted', t('noApps')));
  s.classList.add('span');
  return s;
}

function remote() {
  devices.show();
  const s = section('sPhone', toggle('remote.enabled', 'remoteEnabled', draft.remote, 'enabled'), devices.panel());
  s.classList.add('span');
  return s;
}

function display() {
  const s = select([['ja', '日本語'], ['en', 'English']], lang, (v) => setLang(v));
  return section('sLang', field(t('language'), t('languageD'), s));
}

// ---------- 保存 ----------

function touch() {
  if (!bar) return;
  const dirty = changed().length > 0;
  bar.hidden = !dirty && !message;
  bar.querySelector('p').textContent = message || t('unsaved');
  bar.querySelector('p').classList.toggle('error-text', !!message);
}

function saveBar() {
  const save = button(t('save'), 'btn-primary', submit);
  save.disabled = saving || conflict || !S.online;
  const discard = button(conflict ? t('retry') : t('discard'), '', () => { draft = clone(orig); errors = {}; message = ''; load(); });
  bar = add(el('div', 'savebar'), add(el('p'), ''), discard, save);
  bar.setAttribute('role', 'status');
  touch();
  return bar;
}

async function submit() {
  const patch = { version: orig.version };
  for (const k of changed()) patch[k] = draft[k];
  saving = true;
  const r = await api('settings', patch, 'PATCH');
  saving = false;
  if (r.ok) {
    adopt(r.data);
    draw();
    toast(t('saved'));
    return;
  }
  errors = r.data.error?.fields || {};
  conflict = r.status === 409;
  message = conflict ? t('conflict') : errorText(r);
  // 画面に対応する欄が無い理由は、まとめて出す
  draw();
  const extra = Object.entries(errors).filter(([k]) => !root.querySelector(`[data-key="${CSS.escape(k)}"]`)).map(([k, v]) => `${k}: ${lang === 'ja' ? v : t('e_field')}`);
  if (extra.length) { message = [message, ...extra].join(' / '); touch(); }
  root.querySelector('[aria-invalid="true"]')?.focus();
}

function draw() {
  const head = el('h2', '', t('settingsTitle'));
  const y = window.scrollY;
  if (!isAdmin()) {
    phonePanel = phonePanel || phone.panel();
    root.replaceChildren(head, add(el('div', 'grid'), phonePanel, display()));
    return;
  }
  bar = null;
  if (!draft) {
    root.replaceChildren(head, message
      ? add(el('div', 'empty'), el('p', '', message), add(el('div', 'actions'), button(t('retry'), '', load)))
      : el('div', 'empty', t('loading')), add(el('div', 'grid'), display()));
    return;
  }
  root.replaceChildren(head, add(el('div', 'grid'), add(el('div', 'stack-lg'), stops(), display()), add(el('div', 'stack-lg'), power(), cloud()), apps(), remote()), saveBar());
  window.scrollTo(0, y);
}
