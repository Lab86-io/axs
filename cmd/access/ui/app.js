const $ = id => document.getElementById(id)
const el = (tag, props = {}, ...kids) => { const e = Object.assign(document.createElement(tag), props); e.append(...kids); return e }

// The token is for this tab, unless access ui runs with --keep-link.
let token = location.hash.slice(1)
if (token.startsWith('keep.')) localStorage.setItem('access', token = token.slice(5))
else if (token) { sessionStorage.setItem('access', token); history.replaceState(null, '', '/') }
else token = sessionStorage.getItem('access') || localStorage.getItem('access') || sessionStorage.getItem('axs') || localStorage.getItem('axs') || ''

class Refused extends Error { constructor(e) { super(e.message); this.code = e.code } }

async function api(path, data, extra = {}) {
  const r = await fetch('/api/' + path, {
    method: data === undefined ? 'GET' : 'POST', headers: { Authorization: 'Bearer ' + token },
    body: data === undefined || data instanceof Blob ? data : JSON.stringify(data), ...extra })
  if (r.status === 401) throw new Refused({ code: 'token', message: 'This page needs the full link that access ui printed.' })
  if (r.status === 400) throw new Refused((await r.json()).error)
  if (!r.ok) throw new Error('HTTP ' + r.status)
  return r
}

// --- the list of machines ---------------------------------------------------

const ago = ms => {
  const m = Math.max(0, Math.round((Date.now() - ms) / 60000))
  return m < 1 ? 'just now' : m < 60 ? `${m} min ago` : m < 2880 ? `${Math.round(m / 60)} h ago` : `${Math.round(m / 1440)} days ago`
}
const label = j => j.title || (j.argv || []).join(' ') || 'Terminal'

async function refresh() {
  let names
  try { names = (await (await api('hosts')).json()).hosts } catch (e) {
    $('hosts').replaceChildren(el('div', { className: 'host' }, el('p', { className: 'bad', textContent: e instanceof Refused ? e.message : 'access ui is not answering. Is it still running?' })))
    return
  }
  if (!names.length) {
    $('hosts').replaceChildren(el('div', { className: 'host' }, el('p', { textContent: 'No machines yet. Add one in a terminal with: access up user@host' })))
    return
  }
  for (const box of [...$('hosts').children]) if (!names.includes(box.dataset.host)) box.remove()
  await Promise.all(names.map(async (host, i) => {
    let box = [...$('hosts').children].find(b => b.dataset.host === host)
    if (!box) {
      box = el('section', { className: 'host' },
        el('div', {}, el('h2', { textContent: host }), el('button', { textContent: 'New terminal', onclick: () => open(host) })),
        el('p', { textContent: 'Connecting' }), el('ul', { className: 'jobs' }))
      box.dataset.host = host
      $('hosts').insertBefore(box, $('hosts').children[i] || null)
    }
    const note = box.querySelector('p')
    try {
      const { jobs } = await (await api('jobs?host=' + encodeURIComponent(host))).json()
      const terms = jobs.filter(j => j.screen && j.state === 'running')
      note.className = ''
      note.textContent = terms.length ? '' : 'No terminals open'
      note.hidden = !!terms.length
      const items = terms.map(j => {
        const b = el('button', { className: 'open', onclick: () => open(host, j.job, label(j)) },
          el('b', { textContent: label(j) }), el('small', { textContent: `Started ${ago(j.started_at)}${j.viewers ? `, open on ${j.viewers} screen${j.viewers > 1 ? 's' : ''}` : ''}` }))
        if (now && now.job === j.job) b.setAttribute('aria-current', 'true')
        return el('li', {}, b, el('button', { className: 'stop', textContent: 'End', ariaLabel: 'End ' + label(j), onclick: async () => {
          if (confirm(`End “${label(j)}” on ${host}? Programs in it will stop.`)) { await api('stop', { host, job: j.job }).catch(e => say(e.message)); refresh() }
        } }))
      })
      if (!box.contains(document.activeElement)) box.querySelector('ul').replaceChildren(...items)
    } catch (e) {
      note.hidden = false
      note.className = 'bad'
      note.textContent = e.code === 'forbidden' ? 'Your key may not list what runs here.' : 'Not reachable right now.'
    }
  }))
}

// --- one terminal -----------------------------------------------------------

let now = null // the terminal on screen
const term = $('term'), scr = $('scr'), hist = $('hist')
const BOLD = 1, FAINT = 2, ITALIC = 4, REVERSE = 32, HIDDEN = 64, STRIKE = 128
const M = { hidden: 1, alt: 2, reverse: 2048 }
const base16 = ['#24404d', '#ef7d73', '#7fc79a', '#e2be6a', '#79b4e8', '#dc93c8', '#69c3cc', '#c8d8dd',
  '#61808e', '#ff9e94', '#9fe0b6', '#f5d68c', '#9fcbf4', '#f0b2de', '#8fdce3', '#ffffff']

function color(c) {
  if (!c) return ''
  const v = c & 0xffffff
  if (c >>> 24 === 2) return '#' + v.toString(16).padStart(6, '0')
  if (v < 16) return base16[v]
  if (v > 231) { const g = 8 + (v - 232) * 10; return `rgb(${g},${g},${g})` }
  const n = v - 16, s = x => x ? 55 + x * 40 : 0
  return `rgb(${s(Math.floor(n / 36))},${s(Math.floor(n / 6) % 6)},${s(n % 6)})`
}

function paintRow(runs) {
  const row = el('div')
  for (const r of runs) {
    const a = r.a || 0, web = r.l && /^https?:\/\//.test(r.l)
    const s = el(web ? 'a' : 'span', { textContent: r.t })
    if (web) { s.href = r.l; s.target = '_blank'; s.rel = 'noreferrer' }
    let fg = color(r.f), bg = color(r.b)
    if ((a & BOLD) && r.f >>> 24 === 1 && (r.f & 255) < 8) fg = base16[(r.f & 255) + 8]
    if (a & REVERSE) [fg, bg] = [bg || 'var(--t-bg)', fg || 'var(--t-fg)']
    const st = s.style
    if (fg || web) st.color = fg || 'inherit'
    if (bg) st.background = bg
    if (a & BOLD) st.fontWeight = 700
    if (a & FAINT) st.opacity = .65
    if (a & ITALIC) st.fontStyle = 'italic'
    if (a & HIDDEN) st.visibility = 'hidden'
    const lines = [(a >> 8) && 'underline', (a & STRIKE) && 'line-through'].filter(Boolean)
    if (lines.length) st.textDecoration = lines.join(' ') + (a >> 8 === 3 ? ' wavy' : '') + (r.u ? ' ' + color(r.u) : '')
    if (r.w) { st.display = 'inline-block'; st.width = r.w + 'ch'; st.overflow = 'hidden'; st.verticalAlign = 'top' }
    row.append(s)
  }
  return row
}

// markCursor splits the row's text so that one cell can be highlighted.
function markCursor(row, x) {
  let at = 0
  for (const s of [...row.children]) {
    const wide = s.style.width ? parseInt(s.style.width) : 0, chars = [...s.textContent], w = wide || chars.length
    if (x < at + w) {
      if (wide) { s.classList.add('cur'); return }
      const part = (t, c) => { const p = s.cloneNode(); p.textContent = t; if (c) p.classList.add('cur'); return p }
      const i = x - at
      s.replaceWith(...[i && part(chars.slice(0, i).join('')), part(chars[i], true), i + 1 < w && part(chars.slice(i + 1).join(''))].filter(Boolean))
      return
    }
    at += w
  }
  row.append(' '.repeat(Math.max(0, x - at)), el('span', { className: 'cur', textContent: ' ' }))
}

function cell() {
  const probe = el('span', { textContent: 'M'.repeat(50) })
  probe.style.cssText = 'position:absolute;visibility:hidden;white-space:pre'
  term.append(probe)
  const r = probe.getBoundingClientRect()
  probe.remove()
  return { w: r.width / 50, h: parseFloat(getComputedStyle(scr).lineHeight) }
}

function size() {
  const c = cell(), cs = getComputedStyle(term)
  return { cols: Math.floor((term.clientWidth - parseFloat(cs.paddingLeft) - parseFloat(cs.paddingRight)) / c.w),
    rows: Math.floor((term.clientHeight - parseFloat(cs.paddingTop) - parseFloat(cs.paddingBottom)) / c.h) }
}

function frame(t, f) {
  const stick = term.scrollTop + term.clientHeight >= term.scrollHeight - 30
  if (f.hist) {
    if (f.skipped) hist.append(el('div', { textContent: `[${f.skipped} lines skipped to keep up]` }))
    hist.append(...f.hist.map(paintRow))
    while (hist.childElementCount > 5000) hist.firstChild.remove()
  }
  if (f.rows) {
    if (f.w !== t.w) t.rows = []
    t.w = f.w
    t.rows.length = f.h
    for (const [i, r] of Object.entries(f.rows)) t.rows[i] = r
    const c = cell()
    // Only touch rows that changed, plus the ones the cursor left and entered.
    const dirty = new Set([...Object.keys(f.rows).map(Number), t.y, f.y])
    while (scr.childElementCount > f.h) scr.lastChild.remove()
    for (let i = 0; i < f.h; i++) {
      if (i < scr.childElementCount && !dirty.has(i)) continue
      const row = paintRow(t.rows[i] || [])
      if (i === f.y && !(f.modes & M.hidden)) markCursor(row, f.x)
      i < scr.childElementCount ? scr.children[i].replaceWith(row) : scr.append(row)
    }
    t.y = f.y
    hist.hidden = !!(f.modes & M.alt)
    scr.style.filter = f.modes & M.reverse ? 'invert(1)' : ''
    if (f.title) { t.title = f.title; $('title').textContent = f.title; document.title = f.title }
    pictures(t, f.images || [], c)
  }
  if (f.bell && document.hidden) document.title = '• ' + (t.title || 'Access')
  if (f.online !== undefined) {
    $('link').className = f.online ? '' : 'off'
    $('link').textContent = f.online ? `${f.rtt} ms` : f.since > 1 ? `Reconnecting, last heard ${f.since} s ago` : 'Connecting'
  }
  if (f.clipboard) navigator.clipboard?.writeText(f.clipboard).then(() => say('Copied.'), () => say('A program wants to copy text.', 'Copy', () => navigator.clipboard.writeText(f.clipboard)))
  if (f.notify) { say(f.notify); if (document.hidden && window.Notification?.permission === 'granted') new Notification(t.host, { body: f.notify }) }
  if (f.show) say(`Open ${f.show}?`, 'Open', () => show(t, f.show))
  if (stick) term.scrollTop = term.scrollHeight
}

// Pictures sit in their own layer after the rows.
const pics = new Map()
function pictures(t, list, c) {
  let layer = term.querySelector('.pics')
  if (!list.length) { layer?.remove(); return }
  if (!layer) { layer = el('div', { className: 'pics' }); layer.style.cssText = 'position:absolute;inset:0;pointer-events:none' ; scr.after(layer) }
  layer.style.position = 'relative'; layer.style.height = 0; layer.style.top = -f0(scr) + 'px'
  layer.replaceChildren(...list.map(p => {
    const i = el('img', { alt: '' })
    i.style.cssText = `position:absolute;left:${p.X * c.w + p.OX}px;top:${p.Y * c.h + p.OY}px;width:${p.W * c.w}px;height:${p.H * c.h}px`
    if (!pics.has(p.ID)) pics.set(p.ID, api(`image?sid=${t.sid}&id=${encodeURIComponent(p.ID)}`).then(r => r.blob()).then(b => URL.createObjectURL(b)))
    pics.get(p.ID).then(u => { i.src = u }, () => pics.delete(p.ID))
    return i
  }))
}
const f0 = e => e.getBoundingClientRect().height

async function open(host, job = '', title = '') {
  if (now) now.gone = true, now.abort?.abort()
  const t = now = { host, job, title, rows: [], y: 0, queue: [], n: 0 }
  hist.replaceChildren(); scr.replaceChildren(); pics.clear(); hush()
  $('view').hidden = false
  $('title').textContent = title || 'New terminal'
  $('host').textContent = host
  $('link').textContent = 'Connecting'; $('link').className = ''
  history.pushState({ term: true }, '')
  term.focus()
  for (let wait = 200; !t.gone; wait = Math.min(wait * 2, 3000)) {
    t.abort = new AbortController()
    try {
      t.size = size()
      const r = await api('live', { sid: t.sid, host, job: t.job, ...t.size }, { signal: t.abort.signal })
      const rd = r.body.pipeThrough(new TextDecoderStream()).getReader()
      t.rows = []
      for (let buf = ''; ;) {
        const { value, done } = await rd.read()
        if (done) break
        buf += value
        const lines = buf.split('\n')
        buf = lines.pop()
        for (const line of lines) {
          const f = JSON.parse(line)
          if (t.gone) return
          if (f.sid) { t.sid = f.sid; t.job = f.job; wait = 200; pump(t); refresh(); continue }
          if (f.error) throw new Refused(f.error)
          if (f.exit) { over(t, f.exit); return }
          frame(t, f)
        }
      }
    } catch (e) {
      if (t.gone) return
      if (e instanceof Refused) { $('link').textContent = ''; say(e.message, 'Close', leave); t.gone = true; return }
    }
    if (t.gone) return
    $('link').className = 'off'
    $('link').textContent = 'Reconnecting'
    await new Promise(r => setTimeout(r, wait))
  }
}

function over(t, r) {
  t.gone = true
  $('link').className = ''
  $('link').textContent = r.exit_code ? `Ended with code ${r.exit_code}` : 'Ended'
  say('This terminal has ended.', 'Close', leave)
  refresh()
}

function leave() {
  if (now) { now.gone = true; now.abort?.abort(); now = null }
  $('view').hidden = true
  document.title = 'Access'
  hush()
  refresh()
}

// --- input ------------------------------------------------------------------

function put(x) {
  const t = now
  if (!t || t.gone) return
  const last = t.queue.at(-1)
  if (x.text && !x.paste && last?.text && !last.paste && !last.n && !last.keys) last.text += x.text
  else t.queue.push(x)
  term.scrollTop = term.scrollHeight
  pump(t)
}

// pump sends one request at a time. Each has a number, so sending it again
// after a lost answer cannot type anything twice.
async function pump(t) {
  if (t.busy || !t.sid) return
  t.busy = true
  while (t.queue.length && !t.gone) {
    const x = t.queue[0]
    x.n ||= ++t.n
    try { await api('input', { sid: t.sid, ...x }); t.queue.shift() } catch (e) {
      if (e instanceof Refused) { t.queue.shift(); say(e.message) } else await new Promise(r => setTimeout(r, 500))
    }
  }
  t.busy = false
}

const named = { Enter: 'enter', Tab: 'tab', Escape: 'esc', Backspace: 'backspace', Delete: 'delete', Insert: 'insert', Home: 'home', End: 'end',
  PageUp: 'pageup', PageDown: 'pagedown', ArrowUp: 'up', ArrowDown: 'down', ArrowLeft: 'left', ArrowRight: 'right' }
const box = $('keys')
term.addEventListener('focus', () => box.focus({ preventScroll: true }))
term.addEventListener('mouseup', () => { if (getSelection().isCollapsed) box.focus({ preventScroll: true }) })
box.addEventListener('focus', () => term.classList.add('typing'))
box.addEventListener('blur', () => term.classList.remove('typing'))
box.addEventListener('keydown', e => {
  if (e.isComposing || e.metaKey) return
  let k = named[e.key] || (/^F\d+$/.test(e.key) ? e.key.toLowerCase() : '')
  if (k === 'tab' && e.shiftKey) k = 'shift-tab'
  if (!k && e.ctrlKey && !e.altKey && e.key.length === 1) {
    if (/[cv]/i.test(e.key) && e.shiftKey || e.key === 'v') return // copy and paste
    k = 'ctrl-' + e.key.toLowerCase()
  } else if (!k && e.altKey && !e.ctrlKey && e.key.length === 1 && e.key.charCodeAt(0) < 128) k = 'alt-' + e.key
  if (!k) return
  e.preventDefault()
  put({ keys: [k] })
})
box.addEventListener('input', e => { if (!e.isComposing && box.value) { put({ text: box.value }); box.value = '' } })
box.addEventListener('compositionend', () => { if (box.value) put({ text: box.value }); box.value = '' })

for (const [name, key] of [['Esc', 'esc'], ['Tab', 'tab'], ['Shift Tab', 'shift-tab'], ['Ctrl C', 'ctrl-c'], ['Up', 'up'], ['Down', 'down'], ['Left', 'left'], ['Right', 'right'], ['Ctrl D', 'ctrl-d'], ['Ctrl Z', 'ctrl-z']])
  $('quick').append(el('button', { textContent: name, type: 'button', onpointerdown: e => e.preventDefault(), onclick: () => put({ keys: [key] }) }))
const text = $('text')
const grow = () => { text.style.height = 'auto'; text.style.height = text.scrollHeight + 2 + 'px'; $('send').textContent = text.value ? 'Send' : 'Enter' }
text.addEventListener('input', grow)
$('compose').addEventListener('submit', e => {
  e.preventDefault()
  if (text.value) put({ text: text.value, paste: text.value.includes('\n') })
  put({ keys: ['enter'] })
  text.value = ''
  grow()
})

async function send(files) {
  const t = now
  for (const f of files) {
    say(`Sending ${f.name}`)
    try {
      const { path } = await (await api(`upload?sid=${t.sid}&name=${encodeURIComponent(f.name)}`, f)).json()
      hush()
      if (matchMedia('(pointer: coarse)').matches) { text.value += (text.value && !text.value.endsWith(' ') ? ' ' : '') + path + ' '; grow() } else put({ text: path + ' ', paste: true })
    } catch (e) { say(`Could not send ${f.name}: ${e.message}`) }
  }
}
$('attach').onclick = () => $('file').click()
$('file').onchange = e => { send([...e.target.files]); e.target.value = '' }
$('view').addEventListener('paste', e => {
  const files = [...e.clipboardData.files]
  if (files.length) { e.preventDefault(); send(files) } else if (e.target === box) { e.preventDefault(); put({ text: e.clipboardData.getData('text'), paste: true }) }
})
$('view').addEventListener('dragover', e => e.preventDefault())
$('view').addEventListener('drop', e => { e.preventDefault(); send([...e.dataTransfer.files]) })

// --- messages and previews ----------------------------------------------------

let quiet
function hush() { clearTimeout(quiet); $('said').hidden = true }
function say(msg, action, run) {
  clearTimeout(quiet)
  $('said').replaceChildren(el('span', { textContent: msg }))
  if (action) $('said').append(el('button', { textContent: action, onclick: () => { hush(); run() } }))
  $('said').hidden = false
  quiet = setTimeout(hush, action ? 60000 : 5000)
}

async function show(t, target) {
  // Opened now, while the tap still counts, so the browser allows the new tab.
  const tab = /^https?:/.test(target) ? window.open('about:blank') : null
  try {
    const r = await (await api('show', { sid: t.sid, target })).json()
    if (r.link) { if (tab) { tab.opener = null; tab.location.href = r.link } return }
    if (r.file) { say(`${r.name} is ready.`, 'Open', () => window.open(r.file)); return }
    $('name').textContent = r.name
    $('frame').src = r.frame
    $('shown').hidden = false
  } catch (e) { tab?.close(); say(e.message) }
}
$('close').onclick = () => { $('shown').hidden = true; $('frame').src = 'about:blank'; term.focus() }

$('back').onclick = () => history.back()
addEventListener('popstate', () => { if (!$('shown').hidden) { $('close').click(); history.pushState({ term: true }, '') } else leave() })
let settle
new ResizeObserver(() => {
  clearTimeout(settle)
  settle = setTimeout(() => {
    if (!now || now.gone || $('view').hidden) return
    const z = size()
    if (z.cols > 0 && (z.cols !== now.size?.cols || z.rows !== now.size?.rows)) { now.size = z; put(z) }
    term.scrollTop = term.scrollHeight
  }, 120)
}).observe(term)
document.addEventListener('visibilitychange', () => { if (!document.hidden) { if (now?.title) document.title = now.title; refresh() } })
setInterval(() => { if (!document.hidden) refresh() }, 5000)
refresh()
