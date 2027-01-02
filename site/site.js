// Plays the recording made by "bench/run.sh record", and simulates both shells
// when the visitor types.
'use strict';
const $ = id => document.getElementById(id);
// All commands stay visible when JavaScript is unavailable.
function installPicker(root) {
  const methods = Array.from(root.querySelectorAll('dt'), dt => ({
    label: dt.textContent, command: dt.nextElementSibling.textContent
  }));
  const label = document.createElement('label');
  label.htmlFor = 'method';
  label.textContent = 'Install with';
  const select = document.createElement('select');
  select.id = label.htmlFor;
  for (const { label, command } of methods) select.add(new Option(label, command));
  const platform = navigator.userAgentData?.platform || navigator.platform;
  if (/^Win/i.test(platform)) select.selectedIndex = methods.findIndex(m => m.label.includes('PowerShell'));
  if (/Linux/i.test(platform)) select.selectedIndex = methods.findIndex(m => m.label.includes('No root'));
  const button = document.createElement('button');
  button.type = 'button';
  button.textContent = 'Copy command';
  const command = document.createElement('code');
  const status = document.createElement('span');
  status.setAttribute('role', 'status');
  const update = () => { command.textContent = select.value; status.textContent = ''; };
  select.addEventListener('change', update);
  button.addEventListener('click', async () => {
    const text = select.value;
    try {
      await navigator.clipboard.writeText(text);
      if (select.value === text) status.textContent = 'Copied';
    } catch {
      if (select.value !== text) return;
      window.getSelection().selectAllChildren(command);
      status.textContent = 'Command selected. Use your copy shortcut.';
    }
  });
  update();
  root.replaceChildren(label, select, button, status, command);
}
installPicker($('installer'));

const NS = 'http://www.w3.org/2000/svg';
const COLS = 58, ROWS = 13, SPAN = 32;
const still = matchMedia('(prefers-reduced-motion: reduce)').matches;

// How long each of 72 letters took to appear over ssh, at a 100 ms round trip
// with 5% loss, in the order they were typed. From bench/results.json.
const WAITS = [172, 157, 288, 266, 214, 146, 176, 186, 162, 366, 252, 204, 158, 139, 227, 197, 119, 117, 154, 230, 111, 115, 151, 121, 194, 102, 196, 260, 218, 327, 194, 155, 188, 172, 171, 110, 116, 127, 370, 208, 180, 286, 248, 113, 208, 135, 235, 182, 173, 226, 144, 253, 152, 141, 280, 223, 118, 154, 213, 187, 233, 136, 120, 124, 251, 159, 222, 114, 598, 472, 327, 170];

const BASE = ['#0e2029', '#e08a8a', '#7fc7a4', '#f0dca6', '#8bb8e0', '#e57db4', '#86cfd6', '#dbe7ea', '#6f8b96', '#f0a5a5', '#a5dfc2', '#f7ebc6', '#b2d2ef', '#f0a8cf', '#b1e4e8', '#ffffff'];
const color = c => {
  if (!c) return '';
  const v = c & 0xffffff;
  if (c >>> 24 === 2) return '#' + v.toString(16).padStart(6, '0');
  if (v < 16) return BASE[v];
  if (v > 231) { const g = 8 + (v - 232) * 10; return `rgb(${g},${g},${g})`; }
  const n = v - 16, f = x => x ? 55 + x * 40 : 0;
  return `rgb(${f(n / 36 | 0)},${f((n / 6 | 0) % 6)},${f(n % 6)})`;
};

class Screen {
  constructor(el) {
    const box = document.createElement('div');
    this.rows = Array.from({ length: ROWS }, () => {
      const d = document.createElement('div');
      d.className = 'row';
      box.append(d);
      return d;
    });
    this.cursor = document.createElement('div');
    this.cursor.className = 'cursor';
    box.append(this.cursor);
    el.append(box);
    el.setAttribute('role', 'img');
  }
  row(y, runs) {
    this.rows[y].replaceChildren(...runs.map(r => {
      const s = document.createElement('span');
      s.textContent = r.s;
      if (r.f) s.style.color = color(r.f);
      if (r.b) s.style.background = color(r.b);
      if (r.a & 1) s.style.fontWeight = 700;
      return s;
    }));
  }
  at(x, y) { this.cursor.style.transform = `translate(${x * 100}%, 0)`; this.cursor.style.top = `${y * 1.38}em`; }
}

const screens = { ssh: new Screen($('ssh')), access: new Screen($('access')) };

/* The chart: a course with a sounding, in milliseconds, for every ping. */
const el = (name, attrs, text) => {
  const e = document.createElementNS(NS, name);
  for (const k in attrs) e.setAttribute(k, attrs[k]);
  if (text) e.textContent = text;
  return e;
};
function drawChart({ from, now, pings, cuts, marks }) {
  const svg = $('chart'), w = svg.clientWidth, out = [];
  if (!w) return;
  const x = t => (t - from) / SPAN * w;
  const y = t => 44 + 9 * Math.sin((x(t) / w) * 7.5) + 4 * Math.sin((x(t) / w) * 19);
  const path = (a, b) => {
    let d = '';
    for (let t = a; t < b + .2; t += .2) d += (d ? 'L' : 'M') + x(Math.min(t, b)).toFixed(1) + ' ' + y(Math.min(t, b)).toFixed(1);
    return d;
  };
  const line = (a, b, attrs) => b > a && out.push(el('path', { d: path(a, b), fill: 'none', 'stroke-linecap': 'round', ...attrs }));
  line(from, from + SPAN, { stroke: 'var(--rule)', 'stroke-width': 2 });
  let a = from;
  for (const [s, e] of cuts) {
    line(a, Math.min(s, now), { stroke: 'var(--live)', 'stroke-width': 4 });
    a = Math.max(a, e);
    if (now > s && e > from) {
      const to = Math.min(e, now), s0 = Math.max(s, from);
      if (x(to) - x(s0) > 84) out.push(el('text', { class: 'gone', x: (x(s0) + x(to)) / 2, y: y((s0 + to) / 2) - 13 }, 'no network'));
    }
  }
  line(a, now, { stroke: 'var(--live)', 'stroke-width': 4 });
  // Soundings, thinned so that they never touch.
  const every = Math.ceil(34 / (w / SPAN / 2)) / 2;
  for (const [t, ms] of pings) {
    if (t <= from + .3 || t > now || t > from + SPAN - .3 || Math.abs(t / every - Math.round(t / every)) > .01) continue;
    out.push(el('text', { class: 'sound', x: x(t), y: y(t) - 13 }, ms));
  }
  out.push(el('circle', { cx: x(Math.min(now, from + SPAN)), cy: y(Math.min(now, from + SPAN)), r: 7, fill: 'var(--ink)', stroke: 'var(--water)', 'stroke-width': 3 }));
  // The scale bar of a chart, one field per second.
  for (let s = Math.ceil(from); s < from + SPAN; s++) {
    out.push(el('rect', { x: x(s), y: 72, width: w / SPAN, height: 6, fill: s % 2 ? 'var(--deep)' : 'var(--ink)' }));
    if (s % 5 === 0 && s > from && s < from + SPAN - .5) out.push(el('text', { class: 'tick', x: x(s), y: 95 }, s + ' s'));
  }
  out.push(el('rect', { x: 0, y: 72, width: w, height: 6, fill: 'none', stroke: 'var(--ink)' }));
  for (const m of marks) {
    if (m.t > now || m.t < from) continue;
    const top = m.who === 'access' ? 98 : 117, right = x(m.t) + 210 > w;
    out.push(el('line', { x1: x(m.t), x2: x(m.t), y1: y(m.t) + 6, y2: top + 1, stroke: `var(--${m.who === 'access' ? 'live' : 'ssh'})`, 'stroke-width': 2 }));
    out.push(el('rect', { x: right ? x(m.t) - 198 : x(m.t) + 1, y: top - 14, width: 197, height: 18, fill: 'var(--water)' }));
    out.push(el('text', { class: 'back', x: x(m.t) + (right ? -7 : 7), y: top, 'text-anchor': right ? 'end' : 'start' }, `${m.who === 'access' ? 'Access' : 'SSH'} back in ${m.after} s`));
  }
  svg.replaceChildren(...out);
}

/* Recording */
let rec, mode = '', t0 = 0, raf = 0, shown = {};
const ABOUT_REC = 'This is a recording. SSH and Access received the same keystrokes over a link with a 120 ms round trip, 5% packet loss and no network from second 10 to second 16. This replay uses the median SSH recovery from nine runs of version 0.2.0.';
const ABOUT_SIM = 'This is a simulation. The delays of your letters over ssh are 72 that we measured on such a connection, and the time to recover follows our measurements below.';

function seek(t) {
  for (const who of ['ssh', 'access']) {
    const f = rec.frames[who];
    if (!(who in shown) || shown[who] > 0 && f[shown[who] - 1].t > t) { shown[who] = 0; for (let y = 0; y < ROWS; y++) screens[who].row(y, []); }
    const rows = {};
    let last;
    for (; shown[who] < f.length && f[shown[who]].t <= t; shown[who]++) { last = f[shown[who]]; Object.assign(rows, last.rows); }
    for (const y in rows) screens[who].row(+y, rows[y]);
    if (last) screens[who].at(...last.cursor);
  }
  drawChart({
    from: 0, now: t, pings: rec.pings, cuts: [rec.lost],
    marks: [['access', 2], ['ssh', 1]].map(([who, n]) => ({ who, t: rec.lost[1] + rec.back[who], after: rec.back[who].toFixed(n) }))
  });
}
function play() {
  mode = 'recording';
  $('about').textContent = ABOUT_REC;
  $('cut').setAttribute('aria-pressed', 'false');
  $('cut').textContent = 'Cut the network';
  t0 = performance.now();
  cancelAnimationFrame(raf);
  const step = now => {
    if (mode !== 'recording') return;
    const t = Math.max(0, now - t0) / 1000;
    seek(Math.min(t, SPAN));
    if (t < SPAN) raf = requestAnimationFrame(step);
  };
  raf = requestAnimationFrame(step);
}

/* Simulation */
const sim = { shells: {}, cuts: [], pings: [], marks: [], typed: 0, start: 0 };
const PROMPT = 'robot:~$ ';
const run = line => {
  const [cmd, ...args] = line.trim().split(/\s+/);
  switch (cmd) {
    case '': return [];
    case 'echo': return [args.join(' ').replace(/^(["'])(.*)\1$/, '$2')];
    case 'ls': return ['camera.py  motors.py  notes.txt'];
    case 'whoami': return ['you'];
    case 'uname': return ['Linux'];
    case 'date': return [new Date().toString().slice(0, 33)];
    case 'help': return ['echo, ls, whoami, uname, date, or cut the network'];
    case 'ssh': return ['Why would you do that?'];
  }
  return [`sh: ${cmd}: not found`];
};
class Shell {
  constructor(who) { this.who = who; this.lines = [PROMPT]; this.queue = []; this.dirty = true; }
  apply(k) {
    const i = this.lines.length - 1;
    if (k === '\b') { if (this.lines[i].length > PROMPT.length) this.lines[i] = this.lines[i].slice(0, -1); }
    else if (k === '\r') { this.lines.push(''); }
    else if (typeof k === 'object') { this.lines.splice(-1, 1, ...k.out.map(s => s.slice(0, COLS)), PROMPT); }
    else if (this.lines[i].length < COLS - 1) this.lines[i] += k;
    this.lines = this.lines.slice(-ROWS);
    this.dirty = true;
  }
  add(at, k) {
    const n = this.queue.length;
    this.queue.push({ at: n ? Math.max(at, this.queue[n - 1].at) : at, k });
  }
  tick(now, banner) {
    while (this.queue.length && this.queue[0].at <= now) this.apply(this.queue.shift().k);
    if (!this.dirty && banner === this.banner) return;
    this.dirty = false;
    this.banner = banner;
    const s = screens[this.who];
    for (let y = 0; y < ROWS; y++) s.row(y, this.lines[y] ? [{ s: this.lines[y] }] : []);
    if (banner) s.row(0, [{ s: banner.padEnd(COLS), f: 1 << 24, b: 1 << 24 | 3 }]);
    s.at(this.lines[this.lines.length - 1].length, this.lines.length - 1);
  }
}
const clock = () => (performance.now() - sim.start) / 1000;
const isCut = () => sim.cuts.length > 0 && sim.cuts[sim.cuts.length - 1][1] === Infinity;

function live() {
  if (mode === 'live') return;
  mode = 'live';
  cancelAnimationFrame(raf);
  shown = {};
  Object.assign(sim, { shells: { ssh: new Shell('ssh'), access: new Shell('access') }, cuts: [], pings: [], marks: [], start: performance.now(), line: '' });
  $('about').textContent = ABOUT_SIM;
  let next = .5, drawn = 0;
  const step = () => {
    if (mode !== 'live') return;
    const now = clock();
    for (; next <= now; next += .5) if (!isCut() && Math.random() > .05) sim.pings.push([next, 95 + Math.round(Math.random() * 40)]);
    const gone = isCut() ? Math.floor(now - sim.cuts[sim.cuts.length - 1][0]) : 0;
    sim.shells.ssh.tick(now, '');
    sim.shells.access.tick(now, gone >= 5 ? ` Reconnecting. Last heard ${gone}s ago. Your typing is kept.` : '');
    if (now - drawn > .05) { drawn = now; drawChart({ from: Math.max(0, Math.ceil(now - SPAN + 4)), now, pings: sim.pings, cuts: sim.cuts, marks: sim.marks }); }
    raf = requestAnimationFrame(step);
  };
  raf = requestAnimationFrame(step);
}
function press(k) {
  live();
  const { ssh, access } = sim.shells, now = clock(), wait = WAITS[sim.typed++ % WAITS.length] / 1000, trip = .1 + Math.random() * .03;
  // Whatever is typed without a network is stuck until it returns.
  const held = isCut();
  const add = (sh, late, x) => held ? sh.held.push(x) : sh.add(now + late, x);
  if (held) for (const s of [ssh, access]) s.held ||= [];
  add(ssh, wait, k);
  access.add(now, k);
  if (k === '\r') {
    const out = { out: run(sim.line) };
    sim.line = '';
    add(ssh, wait + .01, out);
    add(access, trip, out);
  } else sim.line = k === '\b' ? sim.line.slice(0, -1) : sim.line + k;
}
function toggle() {
  live();
  const now = clock(), cut = !isCut();
  $('cut').setAttribute('aria-pressed', cut);
  $('cut').textContent = cut ? 'Restore the network' : 'Cut the network';
  if (cut) { sim.cuts.push([now, Infinity]); return; }
  const c = sim.cuts[sim.cuts.length - 1];
  c[1] = now;
  // Medians: 3.6 s after 5 s, 13.9 s after 20 s. access: 0.07 s and 0.11 s.
  const after = { ssh: Math.max(.2, (now - c[0]) * .7), access: .1 };
  for (const who in after) {
    const sh = sim.shells[who];
    for (const x of sh.held || []) sh.add(now + after[who], x);
    sh.held = [];
    sim.marks.push({ who, t: now + after[who], after: after[who].toFixed(who === 'access' ? 2 : 1) });
  }
}

const keys = $('keys');
let before = '';
keys.addEventListener('input', () => {
  const v = keys.value.replace(/[^\x20-\x7e\xa0-\uffff]/g, '');
  let same = 0;
  while (same < v.length && v[same] === before[same]) same++;
  for (let i = before.length; i > same; i--) press('\b');
  for (const c of v.slice(same)) press(c);
  before = v;
});
$('try').addEventListener('submit', e => { e.preventDefault(); press('\r'); keys.value = before = ''; });
$('cut').addEventListener('click', toggle);
$('again').addEventListener('click', () => { if (rec) play(); });

fetch('replay.json').then(r => r.json()).then(r => {
  rec = r;
  window.seekRecording = t => { mode = 'still'; cancelAnimationFrame(raf); $('about').textContent = ABOUT_REC; seek(t); };
  if (still) { window.seekRecording(20); return; }
  if (new URLSearchParams(location.search).has('still')) return;
  const seen = new IntersectionObserver(e => { if (e[0].isIntersecting) { seen.disconnect(); if (!mode) play(); } }, { threshold: .4 });
  seen.observe($('ssh'));
  $('about').textContent = ABOUT_REC;
});
addEventListener('resize', () => { if (rec && mode === 'recording' && performance.now() - t0 > SPAN * 1000) seek(SPAN); });
