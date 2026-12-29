// このPCでのスマホ登録。QRの表示、番号の照合、承認、端末の一覧と失効。
import { t } from './i18n.js';
import { el, add, button, command, select, ask, request, errorText, toast, dateTime, duration } from './ui.js';
import { S } from './store.js';

let box = null;
const parts = {};
let status = null;
let code = null;       // 表示中の登録コード
let timer = 0;
let pendingSig = '';

export function panel() {
  if (box) return box;
  box = el('div', 'stack');
  for (const name of ['status', 'code', 'pending', 'devices']) box.append(parts[name] = el('div', 'stack'));
  return box;
}

const visible = () => S.view === 'settings' && box && box.isConnected && !document.hidden;

export function show() {
  panel();
  refresh();
  clearInterval(timer);
  timer = setInterval(() => {
    if (!visible()) return;
    drawCountdown();
    if (code && Date.now() % 2000 < 1000) pending();
  }, 1000);
}

async function refresh() {
  const r = await request('/admin/api/remote/status');
  status = r.ok ? r.data : null;
  drawStatus(r);
  await Promise.all([pending(), devices()]);
}

function drawStatus(r) {
  const s = status;
  if (!s) { parts.status.replaceChildren(el('p', 'muted', r.status === 404 ? t('notAvailable') : errorText(r))); return; }
  const kids = [];
  const note = !s.installed ? t('tsNo') : !s.loggedIn ? t('tsLogin') : !s.url ? t('tsNoHttps') : t('tsReady', { url: s.url });
  kids.push(el('p', s.url ? '' : 'error-text', note));
  if (s.error) kids.push(el('p', 'error-text', s.error));
  if (s.commands?.on) {
    kids.push(el('p', 'muted', t('serveNote')));
    for (const [k, v] of [['serveOn', s.commands.on], ['serveStatus', s.commands.status], ['serveOff', s.commands.off]]) {
      kids.push(add(el('div'), el('p', 'group-title', t(k)), command(v)));
    }
  }
  if (!s.listening) kids.push(el('p', 'muted', t('notListening')));
  const start = button(t('addPhone'), 'btn-primary', issueCode);
  start.disabled = !s.url || !s.listening;
  kids.push(add(el('div', 'actions'), start));
  parts.status.replaceChildren(...kids);
}

async function issueCode() {
  const r = await request('/auth/admin/codes', { baseUrl: status.url });
  if (!r.ok) { toast(r.status === 404 ? t('notAvailable') : errorText(r), null, true); return; }
  code = r.data;
  const kids = [];
  if (code.qr) {
    // SVG は画像として読む(画面の中に要素として入れない)
    const img = el('img', 'qr');
    img.src = 'data:image/svg+xml;charset=utf-8,' + encodeURIComponent(code.qr);
    img.alt = t('qrAlt');
    kids.push(el('p', '', t('scanQR')), img);
  }
  kids.push(add(el('p'), el('span', 'muted', t('manualCode') + ': '), el('strong', 'code', code.short)), el('p', 'muted left'));
  parts.code.replaceChildren(...kids);
  drawCountdown();
  parts.code.scrollIntoView({ block: 'nearest' });
}

function drawCountdown() {
  const left = parts.code?.querySelector('.left');
  if (!left || !code) return;
  const s = (Date.parse(code.expiresAt) - Date.now()) / 1000;
  if (s > 0) left.textContent = t('codeLeft', { t: duration(s) });
  else { code = null; parts.code.replaceChildren(el('p', 'muted', t('codeExpired'))); }
}

async function pending() {
  const r = await request('/auth/admin/pending');
  const list = r.ok && Array.isArray(r.data) ? r.data : [];
  const sig = JSON.stringify(list);
  if (sig === pendingSig && parts.pending.children.length === (list.length ? list.length + 1 : 0)) return;
  pendingSig = sig;
  if (!list.length) { parts.pending.replaceChildren(); return; }
  // 申し込みが来たコードはもう使えない
  code = null;
  parts.code.replaceChildren();
  parts.pending.replaceChildren(el('h4', '', t('pendingTitle')), ...list.map((p) => {
    const role = select([['view', t('roleView')], ['queue', t('roleQueue')]], 'view');
    role.setAttribute('aria-label', t('role'));
    return add(el('div', 'subcard stack'), el('strong', 'name', p.name), el('p', 'verify', p.verify), el('p', '', t('checkNumber')),
      add(el('div', 'actions end'), role,
        button(t('reject'), 'btn-danger', () => answer(p, 'reject', {})),
        button(t('approve'), 'btn-primary', () => answer(p, 'approve', { role: role.value }))));
  }));
  parts.pending.scrollIntoView({ block: 'nearest' });
}

async function answer(p, what, body) {
  const r = await request(`/auth/admin/pending/${encodeURIComponent(p.requestId)}/${what}`, body);
  if (!r.ok) toast(errorText(r), null, true);
  else if (what === 'approve') toast(t('approved', { name: p.name }));
  pendingSig = '';
  await Promise.all([pending(), devices()]);
}

async function devices() {
  const r = await request('/auth/admin/devices');
  if (!r.ok || !Array.isArray(r.data)) { parts.devices.replaceChildren(); return; }
  const active = r.data.filter((d) => !d.revoked);
  const revoke = (title, path) => ask(title, t('revokeText'), [[t('revoke'), 'btn-solid-danger', async () => {
    const x = await request(path, {});
    if (!x.ok) toast(errorText(x), null, true); else toast(t('revokedDone'));
    devices();
  }]]);
  const rows = r.data.map((d) => add(el('li', 'subcard stack'),
    add(el('p', 'badges'), el('strong', 'name', d.name), el('span', 'badge', t(d.role === 'queue' ? 'roleQueue' : 'roleView')), d.revoked && el('span', 'badge badge-warn', t('revoked'))),
    el('p', 'muted', `${t('registered', { t: dateTime(d.created) })}${t('sep')}${t('lastSeen', { t: d.lastSeen && !d.lastSeen.startsWith('0001') ? dateTime(d.lastSeen) : t('never') })}`),
    !d.revoked && add(el('div', 'actions end'), button(t('revoke'), 'btn-danger', () => revoke(t('revokeTitle', { name: d.name }), `/auth/admin/devices/${encodeURIComponent(d.id)}/revoke`)))));
  parts.devices.replaceChildren(el('h4', '', t('devices')),
    rows.length ? add(el('ul', 'subcards'), ...rows) : el('p', 'muted', t('noDevices')),
    active.length > 1 ? add(el('div', 'actions'), button(t('revokeAll'), 'btn-danger', () => revoke(t('revokeAllTitle'), '/auth/admin/revoke-all'))) : '');
}
