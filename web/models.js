// モデルの画面。状態、読み込みと解放、別名、直近のエラー、クラウドの接続先。
import { t, has, coded } from './i18n.js';
import { el, add, button, command, issue, api, fail, errorText, toast, money, number } from './ui.js';
import { S, isAdmin } from './store.js';

let root = null;
let list = null;      // /models の結果
let providers = null;
let seen = '';
let busy = '';        // 読み込み・解放を頼んでいるモデル

const signature = () => S.role + JSON.stringify(S.models);

export function show(container) {
  root = container;
  load();
}

export function onState() {
  if (signature() !== seen) load();
}

async function load() {
  seen = signature();
  if (!isAdmin()) { list = null; providers = null; draw(); return; }
  if (!list) draw();
  const [m, p] = await Promise.all([api('models'), api('cloud/providers')]);
  list = m.ok ? m.data.models : null;
  providers = p.ok ? p.data.providers : null;
  draw();
}

const STATE_ICON = { ready: '●', loading: '◐', idle: '○', failed: '▲' };

function card(m) {
  const li = el('li', 'card stack');
  const state = has('st_' + m.state) ? t('st_' + m.state) : m.state;
  const badges = add(el('p', 'badges'),
    el('span', 'badge' + (m.state === 'failed' ? ' badge-warn' : ''), `${STATE_ICON[m.state] || ''} ${state}`),
    m.where && el('span', 'badge', t(m.where === 'cloud' ? 'whereCloud' : 'whereLocal')));
  add(li, el('h3', 'name', m.name), badges);
  const dl = el('dl', 'facts');
  const fact = (k, v) => add(dl, add(el('div'), el('dt', '', t(k)), el('dd', '', v)));
  if (m.vramMB) fact('vram', `${(m.vramMB / 1024).toFixed(1)} GB`);
  if (m.ctxSize) fact('ctx', number(m.ctxSize));
  if (m.aliases?.length) fact('aliases', m.aliases.join(', '));
  if (dl.children.length) li.append(dl);
  if (m.lastError) {
    const why = coded('x_', m.errorCode, m.lastError);
    if (m.state === 'failed') li.append(issue(t('modelFailed', { name: m.name }), why, t('safeModel'), t('nextModel')));
    else li.append(add(el('p', 'muted'), `${t('modelErr')}: ${why}`));
  }
  if (isAdmin() && m.where === 'local') {
    const actions = el('div', 'actions end');
    if (m.state === 'ready') actions.append(button(t('unload'), '', () => op(m.name, 'unload', 'unloadDone')));
    else actions.append(button(t('load'), '', () => op(m.name, 'load', 'loadDone')));
    for (const b of actions.children) b.disabled = !S.online || !!busy || m.state === 'loading';
    li.append(actions);
  }
  return li;
}

async function op(name, action, done) {
  busy = name;
  draw();
  const r = await api(`models/${encodeURIComponent(name)}/${action}`, {});
  busy = '';
  if (r.ok) { list = r.data.models; toast(t(done, { name })); }
  else if (r.status === 409) toast(errorText(r), null, true);
  else fail(r);
  await load();
}

function provider(p) {
  const li = el('li', 'card stack');
  add(li, el('h3', 'name', p.name));
  if (p.registered) li.append(el('p', '', t('keyYes', { last4: p.last4 || '----' })));
  else add(li, el('p', '', t('keyNo')), command(p.command || `orcaport key set ${p.name}`));
  const ul = el('ul', 'plain');
  for (const m of p.models || []) {
    add(ul, add(el('li'), el('strong', '', m.name), el('p', 'muted', t('price', { i: money(m.input, m.currency), o: money(m.output, m.currency) }))));
  }
  li.append(ul);
  return li;
}

function draw() {
  const models = list || (isAdmin() ? null : S.models);
  const kids = [add(el('div', 'view-head'), el('h2', '', t('modelsTitle')),
    isAdmin() && button(t('setupManage'), '', () => { location.hash = '#setup'; }))];
  if (!models && !S.models.length) kids.push(el('div', 'empty', t('loading')));
  else {
    const shown = models || S.models;
    if (!shown.length) {
      const empty = add(el('div', 'empty'), el('strong', '', t('noModels')), el('p', '', t(isAdmin() ? 'noModelsNext' : 'adminOnly')));
      if (isAdmin()) empty.append(add(el('div', 'actions'), button(t('setupOpen'), 'btn-primary', () => { location.hash = '#setup'; })));
      kids.push(empty);
    } else kids.push(add(el('ul', 'cards'), ...shown.map(card)));
  }
  if (providers) {
    kids.push(el('h2', '', t('providers')));
    kids.push(providers.length ? add(el('ul', 'cards'), ...providers.map(provider)) : el('div', 'empty', t('noProviders')));
  }
  const focused = document.activeElement?.closest('li')?.querySelector('h3')?.textContent;
  root.replaceChildren(...kids);
  // 描き直しで失ったフォーカスを戻す
  if (focused) {
    const h = [...root.querySelectorAll('h3')].find((x) => x.textContent === focused);
    h?.closest('li').querySelector('button:not(:disabled)')?.focus({ preventScroll: true });
  }
}
