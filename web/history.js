// 履歴と利用状況。値の無い日は 0 として描かず、○で示す。
import { t, has, locale, coded } from './i18n.js';
import { el, add, button, select, field, api, errorText, money, number, millis, dateTime } from './ui.js';
import { S, isAdmin } from './store.js';

let root = null;
let days = 30;
let usage = null;
let items = null;
let next = '';
let error = '';
let seq = 0;

export function show(container) {
  root = container;
  load();
}

async function load() {
  const my = ++seq;
  if (!usage) draw();
  const [u, h] = await Promise.all([api('usage?days=' + days), api('history?limit=20')]);
  if (my !== seq) return;
  error = !u.ok ? (isAdmin() ? errorText(u) : t('adminOnly')) : !h.ok ? errorText(h) : '';
  usage = u.ok ? u.data : null;
  items = h.ok ? h.data.items : null;
  next = h.ok ? h.data.next : '';
  draw();
}

async function more() {
  const r = await api(`history?limit=20&before=${encodeURIComponent(next)}`);
  if (!r.ok) return;
  const at = items.length;
  items = items.concat(r.data.items);
  next = r.data.next;
  draw();
  root.querySelectorAll('.record')[at]?.focus();
}

const value = (v, f) => (v === null || v === undefined ? '—' : f(v));
const dayLabel = (key) => new Date(key + 'T00:00:00').toLocaleDateString(locale, { month: 'numeric', day: 'numeric' });

// 期間の全部の日を並べる。記録の無い日は null。
function calendar() {
  const byKey = new Map((usage.byDay || []).map((r) => [r.key, r]));
  const out = [];
  for (let i = usage.days - 1; i >= 0; i--) {
    const d = new Date();
    d.setDate(d.getDate() - i);
    const key = `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`;
    out.push({ key, row: byKey.get(key) || null });
  }
  return out;
}

// ---------- グラフ ----------

const NS = 'http://www.w3.org/2000/svg';
function svg(tag, attrs, text) {
  const e = document.createElementNS(NS, tag);
  for (const [k, v] of Object.entries(attrs)) e.setAttribute(k, v);
  if (text !== undefined) e.textContent = text;
  return e;
}

// 軸の上端はきりのよい数にする。
function nice(max) {
  if (max <= 0) return 1;
  const p = 10 ** Math.floor(Math.log10(max));
  return [1, 2, 4, 5, 10].map((k) => k * p).find((v) => v >= max);
}

// chart は1つの軸のグラフ。series は [{name, values, cls}]。値が null の日は描かない。
function chart(title, keys, series, type, format) {
  const box = el('figure', 'chart card stack');
  box.append(el('figcaption', '', title));
  if (series.length > 1) {
    box.append(add(el('p', 'legend'), ...series.map((s) => add(el('span', 'legend-item'), el('span', 'swatch ' + s.cls), el('span', '', s.name)))));
  }
  const plot = el('div', 'plot');
  const tip = el('div', 'tip');
  tip.hidden = true;
  box.append(plot);
  const all = series.flatMap((s) => s.values).filter((v) => v !== null);
  if (!all.length) { plot.append(el('p', 'muted', t('noData'))); return { box, draw() {} }; }

  const draw = () => {
    const W = Math.max(240, plot.clientWidth), H = 160, L = 48, R = 8, T = 8, B = 24;
    const max = nice(Math.max(...all));
    const step = (W - L - R) / keys.length;
    const x = (i) => L + step * (i + 0.5);
    const y = (v) => T + (H - T - B) * (1 - v / max);
    const g = svg('svg', { viewBox: `0 0 ${W} ${H}`, width: W, height: H, role: 'img', 'aria-label': title });
    for (const v of [0, max / 2, max]) {
      g.append(svg('line', { x1: L, x2: W - R, y1: y(v), y2: y(v), class: 'grid-line' }));
      g.append(svg('text', { x: L - 8, y: y(v) + 4, 'text-anchor': 'end', class: 'axis' }, format(v, true)));
    }
    for (const i of [0, Math.floor((keys.length - 1) / 2), keys.length - 1]) {
      const anchor = i === 0 ? 'start' : i === keys.length - 1 ? 'end' : 'middle';
      const at = i === 0 ? L : i === keys.length - 1 ? W - R : x(i);
      g.append(svg('text', { x: at, y: H - 4, 'text-anchor': anchor, class: 'axis' }, dayLabel(keys[i])));
    }
    series.forEach((s) => {
      if (type === 'bar') {
        const w = Math.min(24, Math.max(1, step - 2));
        s.values.forEach((v, i) => {
          if (v === null || v === 0) return;
          const top = y(v), base = y(0), r = Math.min(4, w / 2, base - top);
          const l = x(i) - w / 2;
          g.append(svg('path', { class: 'mark ' + s.cls, d: `M${l} ${base}V${top + r}Q${l} ${top} ${l + r} ${top}H${l + w - r}Q${l + w} ${top} ${l + w} ${top + r}V${base}Z` }));
        });
      } else {
        let d = '', pen = false;
        s.values.forEach((v, i) => {
          if (v === null) { pen = false; return; }
          d += `${pen ? 'L' : 'M'}${x(i)} ${y(v)}`;
          const alone = !pen && (s.values[i + 1] ?? null) === null;
          if (alone) g.append(svg('circle', { class: 'mark ' + s.cls, cx: x(i), cy: y(v), r: 4 }));
          pen = true;
        });
        g.append(svg('path', { class: 'line ' + s.cls, d }));
      }
    });
    keys.forEach((k, i) => {
      if (series.every((s) => s.values[i] === null)) g.append(svg('circle', { class: 'gap', cx: x(i), cy: y(0) - 4, r: Math.min(3, step / 2) }));
    });
    const cross = svg('line', { class: 'cross', y1: T, y2: H - B, visibility: 'hidden' });
    g.append(cross);
    let at = -1;
    const point = (i) => {
      at = Math.max(0, Math.min(keys.length - 1, i));
      cross.setAttribute('x1', x(at));
      cross.setAttribute('x2', x(at));
      cross.setAttribute('visibility', 'visible');
      tip.replaceChildren(el('span', 'muted', dayLabel(keys[at])), ...series.map((s) => add(el('span'),
        el('strong', '', value(s.values[at], (v) => format(v))), series.length > 1 ? ` ${s.name}` : null)));
      tip.hidden = false;
      tip.classList.toggle('left', x(at) > W / 2);
    };
    const hide = () => { tip.hidden = true; cross.setAttribute('visibility', 'hidden'); };
    g.setAttribute('tabindex', '0');
    g.addEventListener('pointermove', (e) => point(Math.floor((e.clientX - g.getBoundingClientRect().left - L) / step)));
    g.addEventListener('pointerdown', (e) => point(Math.floor((e.clientX - g.getBoundingClientRect().left - L) / step)));
    g.addEventListener('pointerleave', hide);
    g.addEventListener('focus', () => point(at < 0 ? keys.length - 1 : at));
    g.addEventListener('blur', hide);
    g.addEventListener('keydown', (e) => {
      const d = { ArrowLeft: -1, ArrowRight: 1 }[e.key];
      if (d) { e.preventDefault(); point(at + d); }
    });
    plot.replaceChildren(g, tip);
  };
  return { box, draw };
}

// ---------- 表 ----------

function table(head, rows) {
  const tr = (cells, tag) => add(el('tr'), ...cells.map((c, i) => el(tag, i ? 'num' : '', c)));
  return add(el('div', 'scroll'), add(el('table'), add(el('thead'), tr(head, 'th')), add(el('tbody'), ...rows.map((r) => tr(r, 'td')))));
}

const groupRows = (rows) => (rows || []).map((r) => [r.key || t('unknownApp'), number(r.count), `${number(r.promptTokens)} / ${number(r.outputTokens)}`,
  money(r.cost, usage.currency), value(r.chatWaitMedianMs, millis)]);

function record(h) {
  const li = el('li', 'card record');
  li.tabIndex = -1;
  const state = has('js_' + h.state) ? t('js_' + h.state) : h.state;
  add(li,
    add(el('p', 'line'), el('strong', '', h.app || t('unknownApp')), el('span', 'muted', dateTime(h.time))),
    add(el('p', 'badges'), el('span', 'badge' + (h.state === 'failed' ? ' badge-warn' : ''), state),
      el('span', 'badge', t(h.where === 'cloud' ? 'whereCloud' : 'whereLocal'))),
    el('p', '', `${h.model} ・ ${money(h.cost, usage?.currency)}`),
    el('p', 'muted', [t('tok', { i: number(h.promptTokens), o: number(h.outputTokens) }), t('waited', { t: millis(h.queueMs) }), t('took', { t: millis(h.totalMs) })].join(t('sep'))),
    h.err && el('p', 'error-text', coded('x_', h.errCode, h.err)));
  return li;
}

function draw() {
  const period = select([[7, t('nDays', { n: 7 })], [30, t('nDays', { n: 30 })], [90, t('nDays', { n: 90 })]], String(days), (v) => { days = Number(v); load(); });
  period.id = 'period';
  const kids = [add(el('div', 'view-head'), el('h2', '', t('historyTitle')), field(t('period'), '', period))];
  const charts = [];
  if (error) kids.push(add(el('div', 'empty'), el('p', '', error), add(el('div', 'actions'), button(t('retry'), '', load))));
  else if (!usage) kids.push(el('div', 'empty', t('loading')));
  else {
    const total = usage.total;
    const tile = (k, v) => add(el('div'), el('dt', '', t(k)), el('dd', '', v));
    kids.push(add(el('dl', 'stats card'), tile('count', number(total.count)), tile('cost', money(total.cost, usage.currency)),
      tile('waitMed', value(total.chatWaitMedianMs, millis))));
    const notes = [];
    if (total.unknownCost) notes.push(t('costUnknown', { n: total.unknownCost }));
    if (usage.truncated) notes.push(t('truncated'));
    if (notes.length) kids.push(el('p', 'muted', notes.join(' ')));
    if (!total.count) kids.push(el('div', 'empty', t('noData')));
    else {
      const cal = calendar();
      const keys = cal.map((c) => c.key);
      const pick = (f) => cal.map((c) => (c.row === null ? null : f(c.row) ?? null));
      const sec = (v) => (v === null || v === undefined ? null : v / 1000);
      charts.push(
        chart(t('chartCount'), keys, [{ name: t('count'), cls: 's1', values: pick((r) => r.count) }], 'bar', (v) => number(Math.round(v * 10) / 10)),
        chart(t('chartCost', { cur: usage.currency }), keys, [{ name: t('cost'), cls: 's1', values: pick((r) => r.cost) }], 'bar',
          (v, axis) => (axis ? number(v) : money(v, usage.currency))),
        chart(t('chartWait'), keys, [
          { name: t('median'), cls: 's1', values: pick((r) => sec(r.chatWaitMedianMs)) },
          { name: t('p95'), cls: 's2', values: pick((r) => sec(r.chatWaitP95Ms)) },
        ], 'line', (v) => number(Math.round(v * 100) / 100)),
      );
      kids.push(add(el('div', 'charts'), ...charts.map((c) => c.box)), el('p', 'muted', t('noValue')));
      const details = add(el('details', 'card'), el('summary', '', t('asTable')),
        table([t('date'), t('count'), t('cost'), t('median'), t('p95')], cal.slice().reverse().map(({ key, row }) => [dayLabel(key),
          value(row?.count, number), value(row?.cost, (v) => money(v, usage.currency)), value(row?.chatWaitMedianMs, millis), value(row?.chatWaitP95Ms, millis)])));
      kids.push(details);
      const head = [t('name'), t('count'), t('tokens'), t('cost'), t('waitMed')];
      for (const [k, rows] of [['byApp', usage.byApp], ['byModel', usage.byModel]]) {
        kids.push(add(el('section', 'stack'), el('h3', '', t(k)), table(head, groupRows(rows))));
      }
    }
    if (items) {
      const sec = add(el('section', 'stack'), el('h3', '', t('recent')));
      sec.append(items.length ? add(el('ul', 'cards'), ...items.map(record)) : el('div', 'empty', t('noHistory')));
      if (next) sec.append(add(el('div', 'actions'), button(t('moreItems'), '', more)));
      kids.push(sec);
    }
  }
  root.replaceChildren(...kids);
  for (const c of charts) c.draw();
  redraw = () => charts.forEach((c) => c.draw());
}

let redraw = () => {};
let width = window.innerWidth;
window.addEventListener('resize', () => {
  if (S.view !== 'history' || width === window.innerWidth) return;
  width = window.innerWidth;
  redraw();
});
