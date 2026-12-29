// お試し比較。見積もり → 承認 → 並べて比較 → 選択。
import { t } from './i18n.js';
import { el, add, button, field, select, api, errorText, toast, money, millis } from './ui.js';
import { S, bundle, isAdmin } from './store.js';

let root = null;
let bundleId = '';
let label = '';
let providers = null;
let data = null;     // 比較
let model = '';
let samples = 3;
let problem = '';
let busy = false;
let timer = 0;

export function show(container, id) {
  root = container;
  if (id !== bundleId) { bundleId = id; data = null; label = ''; problem = ''; }
  load();
}

export function onState() {
  if (!label && bundle(bundleId)) draw();
}

async function load() {
  draw();
  if (!isAdmin()) return;
  const r = await api('cloud/providers');
  providers = r.ok ? r.data.providers : [];
  if (!r.ok) problem = errorText(r);
  draw();
  if (data?.state === 'running') watch();
}

const cloudModels = () => (providers || []).filter((p) => p.registered).flatMap((p) => p.models.map((m) => ({ ...m, provider: p.name })));
const destination = () => cloudModels().find((m) => m.name === (data ? data.cloudModel : model))?.provider || t('whereCloud');

async function call(path, body) {
  busy = true;
  problem = '';
  draw();
  const r = await api(path, body);
  busy = false;
  if (r.ok) data = r.data;
  else problem = errorText(r);
  draw();
  return r.ok;
}

function watch() {
  clearTimeout(timer);
  timer = setTimeout(async () => {
    if (S.view !== 'compare' || data?.state !== 'running') return;
    const r = await api(`compare/${encodeURIComponent(data.id)}`);
    if (r.ok) data = r.data; else problem = errorText(r);
    draw();
    if (data.state === 'running') watch();
  }, 1500);
}

function side(title, s) {
  const d = add(el('div', 'subcard stack'), el('h4', '', title));
  if (!s.done) d.append(el('p', 'muted', t('notRunning')));
  else {
    d.append(el('p', 'muted', [millis(s.ms), money(s.cost, data.currency)].join(t('sep'))));
    if (s.error) d.append(el('p', 'error-text', s.error));
    d.append(el('p', 'answer', s.content || t('emptyAnswer')));
  }
  return d;
}

const span = (x, f) => (x ? `${f(x.min)} – ${f(x.max)}` : t('unknown'));

function result() {
  const kids = [];
  if (data.state === 'running') kids.push(add(el('p', 'notice', t('cmpRunning'))));
  if (data.state === 'expired') kids.push(el('p', 'notice notice-warn', t('cmpExpired')));
  data.items.forEach((it, i) => {
    kids.push(add(el('section', 'stack'), el('h3', '', t('itemN', { n: i + 1 })),
      add(el('div', 'sides'), side(`${t('whereLocal')} (${data.localModel})`, it.local), side(`${t('whereCloud')} (${data.cloudModel})`, it.cloud))));
  });
  if (data.state === 'done') {
    const card = add(el('section', 'card stack'), el('h3', '', t('restEstimate', { n: data.remaining })),
      el('p', '', t('restTime', { where: t('whereLocal'), time: span(data.localMs, millis) })),
      el('p', '', t('restTime', { where: t('whereCloud'), time: span(data.cloudMs, millis) })),
      el('p', '', t('estCost', { cost: span(data.cloudCost, (v) => money(v, data.currency)) })));
    if (data.choice) card.append(el('p', 'notice', t('chosen', { where: t(data.choice === 'cloud' ? 'whereCloud' : 'whereLocal') })));
    else {
      const choose = (where) => call(`compare/${encodeURIComponent(data.id)}/choose`, { where }).then((ok) => { if (ok) toast(t('chosen', { where: t(where === 'cloud' ? 'whereCloud' : 'whereLocal') })); });
      card.append(add(el('div', 'actions end'), button(t('chooseLocal'), '', () => choose('local')), button(t('chooseCloud'), '', () => choose('cloud'))));
    }
    kids.push(card);
  }
  return kids;
}

function draw() {
  if (!root) return;
  label = bundle(bundleId)?.label || label;
  const kids = [add(el('div', 'view-head'), el('h2', '', t('compareTitle')), button(t('back'), '', () => { location.hash = '#queue'; }))];
  if (!isAdmin()) kids.push(el('div', 'empty', t('adminOnly')));
  else if (!providers) kids.push(el('div', 'empty', t('loading')));
  else {
    kids.push(el('p', '', t('cmpIntro', { label: label || bundleId })));
    const list = cloudModels();
    if (!list.length) kids.push(el('div', 'empty', t('noCloudModel')));
    else if (!data || data.state === 'draft' || data.state === 'expired') {
      model = list.some((m) => m.name === model) ? model : list[0].name;
      const pick = select(list.map((m) => [m.name, `${m.name} (${m.provider})`]), model, (v) => { model = v; data = null; draw(); });
      const count = select([1, 2, 3, 4, 5].map((n) => [String(n), String(n)]), String(samples), (v) => { samples = Number(v); data = null; draw(); });
      pick.id = 'cmp-model';
      count.id = 'cmp-count';
      const estimate = button(t('estimate'), data?.state === 'draft' ? '' : 'btn-primary', () => call('compare', { bundleId, cloudModel: model, samples }));
      estimate.disabled = busy;
      kids.push(add(el('div', 'card stack'), field(t('cloudModel'), '', pick), field(t('samples'), '', count), add(el('div', 'actions end'), estimate)));
      if (data?.state === 'draft') {
        const go = button(t('approveSend'), 'btn-primary', async () => {
          if (await call(`compare/${encodeURIComponent(data.id)}/approve`, {}) && data.state === 'running') watch();
        });
        go.disabled = busy;
        kids.push(add(el('div', 'card stack'), el('p', 'fact', t('estCost', { cost: money(data.estimate, data.currency) })),
          el('p', 'notice notice-warn', t('sendWarn', { n: data.items.length, to: destination() })), add(el('div', 'actions end'), go)));
      }
    }
    if (data && data.state !== 'draft') kids.push(...result());
  }
  if (problem) kids.push(el('p', 'notice notice-warn', problem));
  root.replaceChildren(...kids);
}
