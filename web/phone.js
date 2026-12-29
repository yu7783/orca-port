// スマホ側。登録の申し込み、通知の購読、ホーム画面への追加の案内。
import { t } from './i18n.js';
import { el, add, button, check, field, input, request, errorText, toast } from './ui.js';
import { S } from './store.js';

// ---------- 登録 ----------

let poll = 0;

export function pair(root, code) {
  clearInterval(poll);
  const codeInput = input('text', code);
  codeInput.autocomplete = 'off';
  codeInput.spellcheck = false;
  const name = input('text', t('myPhone'));
  name.maxLength = 40;
  const problem = el('p', 'error-text');
  problem.setAttribute('role', 'alert');
  const send = button(t('pairSend'), 'btn-primary');
  send.type = 'submit';
  const form = add(el('form', 'card stack'), el('h2', '', t('pairTitle')), el('p', '', t('pairIntro')),
    // QRから来た場合はコードを見せない
    code ? null : field(t('pairCode'), '', codeInput), field(t('deviceName'), '', name), problem, add(el('div', 'actions end'), send));
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    const c = codeInput.value.trim();
    if (!c || !name.value.trim()) { (c ? name : codeInput).focus(); return; }
    send.disabled = true;
    const r = await request('/auth/pair', { code: c, name: name.value.trim() });
    send.disabled = false;
    if (!r.ok) {
      problem.textContent = errorText(r);
      // QRのコードが使えなければ、手で入れられるようにする
      if (code) { pair(root, ''); root.querySelector('[role="alert"]').textContent = errorText(r); }
      return;
    }
    wait(root, r.data);
  });
  root.replaceChildren(form, iosGuide() || '');
}

function wait(root, ticket) {
  const state = el('p', '', t('pairWait'));
  state.setAttribute('role', 'status');
  const number = el('p', 'verify', ticket.verify);
  const actions = el('div', 'actions end');
  const again = button(t('pairAgain'), '', () => pair(root, ''));
  actions.append(again);
  const card = add(el('div', 'card stack'), el('h2', '', t('pairTitle')), number, state, actions);
  root.replaceChildren(card);
  const stop = (text) => { clearInterval(poll); number.hidden = true; state.textContent = text; };
  poll = setInterval(async () => {
    const r = await request('/auth/pair/status', { requestId: ticket.requestId, pollToken: ticket.pollToken });
    if (r.status === 404) stop(t('pairExpired'));
    else if (!r.ok) return; // 一時的な失敗は次の回で確かめる
    else if (r.data.status === 'rejected') stop(t('pairRejected'));
    else if (r.data.status === 'approved') {
      stop(t('pairOK'));
      actions.replaceChildren(button(t('pairOpen'), 'btn-primary', () => location.reload()));
      actions.firstChild.focus();
    }
  }, 2000);
}

// ---------- ホーム画面への追加 ----------

const isIOS = () => /iP(hone|ad|od)/.test(navigator.userAgent) || (navigator.platform === 'MacIntel' && navigator.maxTouchPoints > 1);
const standalone = () => window.matchMedia('(display-mode: standalone)').matches || navigator.standalone === true;

export function iosGuide() {
  if (!isIOS() || standalone()) return null;
  return add(el('div', 'card stack'), el('h3', '', t('iosTitle')), add(el('ol', 'steps'), el('li', '', t('ios1')), el('li', '', t('ios2')), el('li', '', t('ios3'))));
}

// ---------- 通知 ----------

const KINDS = ['done', 'failed', 'hot', 'budget'];
const bytes = (s) => Uint8Array.from(atob(s.replace(/-/g, '+').replace(/_/g, '/') + '='.repeat((4 - (s.length % 4)) % 4)), (c) => c.charCodeAt(0));

export function panel() {
  const notif = el('section', 'card stack');
  const me = el('section', 'card stack');
  me.append(el('h3', '', t('thisDevice')), el('p', '', S.device));
  me.append(el('p', 'muted', t('yourRole', { role: t(S.role === 'queue' ? 'roleQueue' : 'roleView') })));
  notifications(notif);
  return add(el('div', 'stack'), me, iosGuide(), notif);
}

async function notifications(root) {
  const head = [el('h3', '', t('notif')), el('p', 'muted', t('notifD'))];
  const say = (text) => root.replaceChildren(...head, el('p', '', text));
  // iPhone はホーム画面に追加するまで通知を使えない
  if (isIOS() && !standalone()) { say(t('iosTitle')); return; }
  if (!('serviceWorker' in navigator) || !('PushManager' in window) || !('Notification' in window)) { say(t('notifUnsupported')); return; }
  const cur = await request('/push/subscription');
  if (!cur.ok) { say(cur.status === 404 ? t('notAvailable') : errorText(cur)); return; }
  const on = cur.data.subscribed;
  const kinds = new Set(on ? cur.data.kinds || [] : KINDS);
  let showNames = !!cur.data.showNames;
  const boxes = KINDS.map((k) => check(t('k_' + k), '', kinds.has(k), (v) => { if (v) kinds.add(k); else kinds.delete(k); }));
  const names = check(t('showNames'), t('showNamesD'), showNames, (v) => { showNames = v; });
  // 登録できていない service worker の ready は終わらないので、先に確かめる
  const ready = async () => {
    if (!await navigator.serviceWorker.getRegistration()) throw new Error(t('notifUnsupported'));
    return navigator.serviceWorker.ready;
  };
  const save = button(t(on ? 'notifSave' : 'notifOn'), 'btn-primary', async () => {
    // 許可の確認は、ボタンを押した直後に出す
    if (await Notification.requestPermission() !== 'granted') { toast(t('notifDenied'), null, true); return; }
    try {
      const key = await request('/push/key');
      if (!key.ok) { toast(errorText(key), null, true); return; }
      const reg = await ready();
      const sub = await reg.pushManager.getSubscription()
        || await reg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: bytes(key.data.publicKey) });
      const j = sub.toJSON();
      const r = await request('/push/subscribe', { endpoint: j.endpoint, p256dh: j.keys.p256dh, auth: j.keys.auth, kinds: [...kinds], showNames });
      if (!r.ok) { toast(errorText(r), null, true); return; }
      toast(t('notifSaved'));
      notifications(root);
    } catch (e) {
      toast(e.message, null, true);
    }
  });
  const actions = add(el('div', 'actions end'), on && button(t('notifOff'), '', async () => {
    try {
      const sub = await (await ready()).pushManager.getSubscription();
      if (sub) await sub.unsubscribe();
    } catch { /* ブラウザー側に無くても、サーバー側の登録は消す */ }
    const r = await request('/push/unsubscribe', {});
    if (!r.ok) { toast(errorText(r), null, true); return; }
    toast(t('notifStopped'));
    notifications(root);
  }), save);
  root.replaceChildren(...head, ...boxes, names, actions);
}
