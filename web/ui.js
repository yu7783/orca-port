// 画面の部品と書式。外部から来る文字列は textContent と属性だけで扱う(innerHTML は使わない)。
import { t, locale, lang, coded } from './i18n.js';

export const $ = (id) => document.getElementById(id);

export function el(tag, cls, text) {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  if (text !== undefined && text !== null) e.textContent = text;
  return e;
}

// add は子をまとめて足して親を返す。偽の値は飛ばす。
export const add = (parent, ...kids) => { parent.append(...kids.filter(Boolean)); return parent; };

export function button(text, cls, onClick) {
  const b = el('button', 'btn' + (cls ? ' ' + cls : ''), text);
  b.type = 'button';
  if (onClick) b.addEventListener('click', onClick);
  return b;
}

export function icon(path) {
  const ns = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(ns, 'svg');
  svg.setAttribute('viewBox', '0 0 20 20');
  svg.setAttribute('class', 'icon');
  svg.setAttribute('aria-hidden', 'true');
  const p = document.createElementNS(ns, 'path');
  p.setAttribute('d', path);
  svg.append(p);
  return svg;
}

export const setText = (e, text) => { if (e.textContent !== text) e.textContent = text; };
export const show = (e, on) => { if (e.hidden === on) e.hidden = !on; };
export const announce = (text) => { $('live').textContent = ''; setTimeout(() => { $('live').textContent = text; }, 50); };

// ---------- 書式 ----------

export const clock = (v) => new Date(v).toLocaleTimeString(locale, { hour: '2-digit', minute: '2-digit' });
export const dateTime = (v) => new Date(v).toLocaleString(locale, { month: 'numeric', day: 'numeric', hour: '2-digit', minute: '2-digit' });
export const number = (v) => Number(v).toLocaleString(locale);

export function duration(seconds) {
  const s = Math.max(0, Math.round(seconds));
  const gap = lang === 'en' ? ' ' : '';
  if (s < 60) return t('nSeconds', { n: s });
  if (s < 3600) return t('nMinutes', { n: Math.floor(s / 60) }) + (s < 600 && s % 60 ? gap + t('nSeconds', { n: s % 60 }) : '');
  return t('nHours', { n: Math.floor(s / 3600) }) + gap + t('nMinutes', { n: Math.floor((s % 3600) / 60) });
}

export const millis = (ms) => (ms < 10000 ? t('nSeconds', { n: (ms / 1000).toFixed(1) }) : duration(ms / 1000));

// 不明(null)は 0 にせず「不明」と出す。
export function money(v, currency) {
  if (v === null || v === undefined) return t('unknown');
  const digits = v !== 0 && Math.abs(v) < 0.1 ? 4 : 2;
  try {
    return new Intl.NumberFormat(locale, { style: 'currency', currency: currency || 'USD', minimumFractionDigits: 2, maximumFractionDigits: digits }).format(v);
  } catch {
    return `${v.toFixed(digits)} ${currency || ''}`.trim();
  }
}

// ---------- 通信 ----------

export async function request(path, body, method) {
  try {
    const res = await fetch(path, {
      method: method || (body ? 'POST' : 'GET'),
      headers: body ? { 'Content-Type': 'application/json' } : {},
      body: body ? JSON.stringify(body) : undefined,
    });
    const data = await res.json().catch(() => ({}));
    return { ok: res.ok, status: res.status, data };
  } catch {
    return { ok: false, status: 0, data: { error: t('noConnect') } };
  }
}
export const api = (path, body, method) => request('/admin/api/' + path, body, method);

// 失敗の形は {"error":{code,message,fields}} か {"error":"文"}。
export function errorText(r) {
  const e = r.data && r.data.error;
  const msg = typeof e === 'string' ? e : e && e.message;
  return msg ? coded('e_', e.code, msg) : t('opFailed', { status: r.status });
}

// ---------- 知らせと確認 ----------

let toastTimer = 0;
let toastUndo = null;
let restoreFocus = null;
export const setFocusFallback = (fn) => { restoreFocus = fn; };

export function toast(text, undo, error) {
  clearTimeout(toastTimer);
  toastUndo = undo || null;
  setText($('toast-text'), text);
  $('toast').classList.toggle('error', !!error);
  show($('toast-undo'), !!undo);
  show($('toast'), true);
  fit();
  const hide = () => {
    // 操作しようとしている間は消さない
    if ($('toast').matches(':hover') || $('toast').contains(document.activeElement)) toastTimer = setTimeout(hide, 3000);
    else closeToast();
  };
  toastTimer = setTimeout(hide, 10000);
}

export function closeToast() {
  const had = $('toast').contains(document.activeElement);
  show($('toast'), false);
  toastUndo = null;
  fit();
  if (had && restoreFocus) restoreFocus();
}

export const fail = (r) => toast(errorText(r), null, true);

// 下に重なる表示の分だけ余白を足し、一覧の末尾まで見られるようにする。
export function fit() {
  const h = document.querySelector('.dock').offsetHeight;
  const open = !$('preview').hidden || !$('toast').hidden;
  document.documentElement.style.setProperty('--dock-height', open ? h + 'px' : '0px');
}

export function initUI() {
  $('toast-close').addEventListener('click', closeToast);
  $('toast-undo').addEventListener('click', () => { const u = toastUndo; closeToast(); if (u) u(); });
}

export function ask(title, text, choices) {
  const dialog = $('confirm');
  setText($('confirm-title'), title);
  setText($('confirm-text'), text);
  // close の通知は遅れることがあるので、結果はボタンと Esc(cancel)でその場で返す
  return new Promise((resolve) => {
    const done = (picked) => {
      dialog.oncancel = null;
      dialog.close();
      resolve(picked);
    };
    const no = button(t('cancelDialog'), '', () => done(false));
    $('confirm-actions').replaceChildren(no, ...(choices || []).map(([label, cls, run]) => button(label, cls, () => {
      done(true);
      if (run) run();
    })));
    dialog.oncancel = () => done(false);
    dialog.showModal();
    no.focus();
  });
}

// command はコピーできるコマンドの案内。
export function command(text) {
  const copy = button(t('copy'), 'btn-plain', async () => {
    try { await navigator.clipboard.writeText(text); toast(t('copied')); } catch { /* 選んで写せる */ }
  });
  return add(el('div', 'command'), el('code', '', text), copy);
}

// issue は「起きたこと・無事なもの・次にすること」をまとめた知らせ。
export function issue(title, what, safe, next, action) {
  const dl = el('dl', 'issue');
  for (const [k, v] of [['what', what], ['safe', safe], ['nextStep', next]]) {
    if (v) add(dl, add(el('div'), el('dt', '', t(k)), el('dd', '', v)));
  }
  return add(el('div', 'notice notice-warn stack'), el('strong', '', title), dl, action);
}

let fieldSeq = 0;
// field は見出し・1行の説明・入力欄の組。
export function field(label, desc, control) {
  const id = control.id || (control.id = 'f' + (++fieldSeq));
  const l = el('label', 'field-label', label);
  l.htmlFor = id;
  const wrap = add(el('div', 'field'), l);
  if (desc) {
    const d = el('p', 'muted', desc);
    d.id = id + '-d';
    control.setAttribute('aria-describedby', d.id);
    wrap.append(d);
  }
  wrap.append(control);
  return wrap;
}

export function check(label, desc, checked, onChange) {
  const input = el('input');
  input.type = 'checkbox';
  input.checked = !!checked;
  input.id = 'f' + (++fieldSeq);
  input.addEventListener('change', () => onChange(input.checked, input));
  const l = el('label', 'check');
  const textBox = add(el('span'), el('span', 'field-label', label), desc && el('span', 'muted', desc));
  add(l, input, textBox);
  return l;
}

export function select(options, value, onChange) {
  const s = el('select', 'input');
  for (const [v, label] of options) {
    const o = el('option', '', label);
    o.value = v;
    s.append(o);
  }
  s.value = value;
  if (onChange) s.addEventListener('change', () => onChange(s.value, s));
  return s;
}

export function input(type, value, onInput) {
  const i = el('input', 'input');
  i.type = type;
  if (value !== undefined && value !== null) i.value = value;
  if (onInput) i.addEventListener('input', () => onInput(i.value, i));
  return i;
}
