// SPDX-License-Identifier: AGPL-3.0-or-later
// torrap UI: vanilla JS, no dependencies. All URLs are relative so the UI works under any mount point.
'use strict';

const $ = (id) => document.getElementById(id);
const MAX_ITEMS = 1000;
const TABS = ['overview', 'headers', 'query', 'body', 'raw'];
const DEFAULT_LIST_W = 'minmax(280px,38%)';
const hayCache = new WeakMap();
const seqMap = new WeakMap();
const state = {
  items: [], byId: new Map(), sel: null, tab: 'overview',
  filter: '', paused: false, queue: [], sort: {}, gen: 0,
  clearSeq: 0, loadSeq: 0, inflight: null, rawBody: false, replaying: false
};
const transforms = { rules: [], selected: null, draft: null, results: [], loading: false };
let manageToken = '';
const manageKey = `torrap-manage:${location.pathname}`;
if (location.hash.startsWith('#manage=')) {
  manageToken = location.hash.slice('#manage='.length);
  try { sessionStorage.setItem(manageKey, manageToken); } catch { /* storage unavailable */ }
  history.replaceState(null, '', `${location.pathname}${location.search}`);
} else {
  try { manageToken = sessionStorage.getItem(manageKey) || ''; } catch { /* storage unavailable */ }
}
let initialHash = location.hash.slice(1);
// Number of path segments in the UI prefix (set by the server), used to find the echo server's mount point
// unless overridden by a dedicated capture URL in <meta name="torrap-send">.
const DEPTH = Math.max(1, parseInt(document.querySelector('meta[name="torrap-depth"]')?.content, 10) || 1);
let transformMode = document.querySelector('meta[name="torrap-transforms"]')?.content || 'off';
const TRANSFORM_SCRIPT = 'function transform(body) {\n  return body;\n}\n';
const SEND_BASE = (() => {
  const raw = document.querySelector('meta[name="torrap-send"]')?.content?.trim();
  if (!raw) return null;
  try {
    const u = new URL(raw, location.href);
    if (u.origin !== location.origin) return null;
    u.search = '';
    u.hash = '';
    if (!u.pathname.endsWith('/')) u.pathname += '/';
    return u;
  } catch { return null; }
})();

// ---------- helpers ----------
function h(tag, attrs, ...kids) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v == null || v === false) continue;
    if (k === 'class') el.className = v;
    else if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
    else el.setAttribute(k, v === true ? '' : v);
  }
  for (const kid of kids.flat()) if (kid != null) el.append(kid);
  return el;
}

const SH_CTRL = /[\x00-\x1f\x7f-\x9f\u2028\u2029\u202a-\u202e\u2066-\u2069]/;
function shQuote(s) {
  s = String(s);
  if (!SH_CTRL.test(s)) return `'${s.replaceAll("'", `'\\''`)}'`;
  let out = "$'";
  for (const ch of s) {
    const cp = ch.codePointAt(0);
    if (ch === '\\') out += '\\\\';
    else if (ch === "'") out += "\\'";
    else if (ch === '\n') out += '\\n';
    else if (ch === '\r') out += '\\r';
    else if (ch === '\t') out += '\\t';
    else if (SH_CTRL.test(ch)) {
      out += cp < 0x80
        ? `\\x${cp.toString(16).padStart(2, '0')}`
        : `\\u${cp.toString(16).padStart(4, '0')}`;
    } else {
      out += ch;
    }
  }
  return out + "'";
}

function bytesToB64(bytes) {
  let bin = '';
  for (let i = 0; i < bytes.length; i += 0x8000) {
    bin += String.fromCharCode(...bytes.subarray(i, i + 0x8000));
  }
  return btoa(bin);
}

const fmtBytes = (n) => n < 1024 ? `${n} B` : n < 1048576 ? `${(n / 1024).toFixed(1)} KiB` : `${(n / 1048576).toFixed(1)} MiB`;
const base = () => new URL(SEND_BASE ? SEND_BASE.href : '../'.repeat(DEPTH), location.href);
const b64bytes = (b64) => Uint8Array.from(atob(b64), (c) => c.charCodeAt(0));
const bodyBytes = (r) => r.body_base64 ? b64bytes(r.body_base64) : new TextEncoder().encode(r.body || '');
// Request target exactly as received (raw path + query). r.url is scheme://host + target; slicing avoids
// new URL(), which throws on odd but accepted Host headers and decodes the path.
const full = (r) => {
  const pre = `${r.scheme}://${r.host}`;
  return typeof r.url === 'string' && r.url.startsWith(pre) ? r.url.slice(pre.length) : r.path;
};

function ago(iso) {
  const s = Math.max(0, Math.round((Date.now() - new Date(iso)) / 1000));
  if (s < 5) return 'just now';
  if (s < 60) return `${s}s ago`;
  if (s < 3600) return `${Math.floor(s / 60)}m ago`;
  if (s < 86400) return `${Math.floor(s / 3600)}h ago`;
  return `${Math.floor(s / 86400)}d ago`;
}

let toastTimer;
function toast(msg, isErr = false) {
  const t = $('toast');
  t.textContent = msg;
  t.classList.toggle('err', isErr);
  t.hidden = false;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { t.hidden = true; }, isErr ? 3000 : 1800);
}
async function copy(text, what = 'Copied') {
  try {
    await navigator.clipboard.writeText(text);
    toast(what);
    return true;
  } catch {
    let ok = false;
    const ta = h('textarea', { class: 'clip-ta', 'aria-hidden': 'true' });
    ta.value = text;
    try {
      document.body.append(ta);
      ta.select();
      ok = document.execCommand('copy');
    } catch { ok = false; }
    finally { ta.remove(); }
    if (ok) toast(what);
    else toast('Copy failed', true);
    return ok;
  }
}

// ---------- request derivations ----------
function curlOf(r) {
  const skip = new Set(['content-length', 'host', 'connection', 'accept-encoding']);
  const f = full(r);
  const star = f === '*';
  const b = base();
  const mountPath = b.pathname.replace(/\/$/, '');
  const origin = SEND_BASE ? b.origin : `${r.scheme}://${r.host || location.host}`;
  let target;
  let pathAsIs = false;
  if (star) {
    target = `${origin}${mountPath}/`;
  } else if (f.startsWith('/')) {
    const rawPath = f.split('?')[0].split('#')[0];
    if (safePathSegs(rawPath)) {
      target = `${origin}${mountPath}${f}`;
    } else if (SEND_BASE) {
      // Normalize dot-segments relative to origin root before prefixing mountPath so
      // curl (and any normalizing proxy) stays strictly inside the configured send mount.
      const u = new URL(f, b.origin);
      const cleanPath = u.pathname.replace(/%(2f|5c)/gi, '%25$1');
      target = `${origin}${mountPath}${cleanPath}${u.search}${u.hash}`;
    } else {
      target = `${origin}${mountPath}${f}`;
      pathAsIs = true;
    }
  } else {
    target = SEND_BASE ? `${origin}${mountPath}/` : r.url;
  }
  const parts = ['curl'];
  if (pathAsIs) parts.push('--path-as-is');
  if (/[\[\]{}]/.test(target)) parts.push('-g');
  if (r.method === 'HEAD') parts.push('-I');
  else if (r.method !== 'GET' || star || r.body || r.body_base64) parts.push('-X', shQuote(r.method));
  if (star) parts.push('--request-target', "'*'");
  parts.push(shQuote(target));
  for (const k of Object.keys(r.headers || {}).sort())
    if (!skip.has(k.toLowerCase()))
      for (const v of r.headers[k]) parts.push('-H', shQuote(`${k}: ${v}`));
  if (r.body_base64) return `printf %s ${shQuote(r.body_base64)} | base64 -d | ${parts.join(' ')} --data-binary @-`;
  if (r.body) {
    if (SH_CTRL.test(r.body)) {
      const b64 = bytesToB64(new TextEncoder().encode(r.body));
      return `printf %s ${shQuote(b64)} | base64 -d | ${parts.join(' ')} --data-binary @-`;
    }
    parts.push('--data-raw', shQuote(r.body));
  }
  return parts.join(' ');
}
function rawOf(r) {
  const lines = [`${r.method} ${full(r)} ${r.proto}`];
  if (r.host) lines.push(`Host: ${r.host}`);
  for (const k of Object.keys(r.headers || {}).sort()) {
    if (k.toLowerCase() === 'host') continue;
    for (const v of r.headers[k]) lines.push(`${k}: ${v}`);
  }
  let out = lines.join('\r\n') + '\r\n\r\n';
  if (r.body) out += r.body; else if (r.body_base64) out += `[binary ${r.body_size} bytes]`;
  return out;
}
// shownJSON is the JSON body as the Body tab shows it: raw text when Raw is on, else pretty-printed.
function shownJSON(r) {
  const hasRaw = r.body != null && r.body !== '';
  if (state.rawBody && hasRaw) return r.body;
  return hasRaw ? formatJSON(r.body) : JSON.stringify(r.json, null, 2);
}
// bodyTextOf is what "Copy body" copies for r.
function bodyTextOf(r) {
  if (!r) return '';
  if ('json' in r) return shownJSON(r);
  if (r.body != null && r.body !== '') return r.body;
  if (r.body_base64) return r.body_base64;
  return '';
}
function recordJSON(r) {
  if ('json' in r && r.body) {
    let sentinel = `__TORRAP_JSON_${Math.random().toString(36).slice(2)}_${Date.now()}__`;
    while (r.body.includes(sentinel)) sentinel += '_';
    const formatted = formatJSON(r.body).replaceAll('\n', '\n  ');
    const out = JSON.stringify({ ...r, json: sentinel }, null, 2);
    const needle = JSON.stringify(sentinel);
    const idx = out.indexOf(needle);
    if (idx >= 0) return out.slice(0, idx) + formatted + out.slice(idx + needle.length);
  }
  return JSON.stringify(r, null, 2);
}
function haystack(r) {
  let hay = hayCache.get(r);
  if (hay !== undefined) return hay;
  const hv = Object.entries(r.headers || {}).map(([k, v]) => `${k}: ${v.join(', ')}`).join('\n');
  const files = (r.form?.files || []).map((x) => x.filename).join(' ');
  hay = `${r.id || ''} ${r.method} ${r.path} ${r.url} ${r.client_ip || ''} ${r.forwarded_for || ''} ${files}\n${hv}\n${r.body || ''}`.toLowerCase();
  hayCache.set(r, hay);
  return hay;
}
function matches(r) {
  const terms = state.filter.split(/\s+/).filter(Boolean);
  return !terms.length || terms.every((t) => haystack(r).includes(t));
}
const mcls = (m) => ['GET', 'POST', 'PUT', 'PATCH', 'DELETE'].includes(m) ? `m-${m}` : 'm-other';

// ---------- list ----------
function rowEl(r, fresh) {
  const li = h('li', {
    id: `req-${r.id}`, class: 'row' + (fresh ? ' new' : ''), role: 'option',
    'data-id': r.id, 'aria-selected': String(r.id === state.sel),
    onclick: () => select(r.id)
  },
    h('span', { class: `badge ${mcls(r.method)}` }, r.method),
    h('span', { class: 'r-path', title: full(r) }, full(r)),
    h('span', { class: 'r-time', 'data-t': r.time }, ago(r.time)),
    h('span', { class: 'r-meta' }, h('span', {}, r.client_ip), h('span', {}, r.body_size ? fmtBytes(r.body_size) : 'no body'),
      r.tls ? h('span', {}, 'TLS') : null, r.body_truncated ? h('span', {}, 'truncated') : null, r.body_incomplete ? h('span', {}, 'incomplete') : null));
  return li;
}
function syncActiveDescendant() {
  const list = $('list');
  const active = state.sel && list.querySelector(`[data-id="${CSS.escape(state.sel)}"]`);
  if (active) list.setAttribute('aria-activedescendant', active.id);
  else list.removeAttribute('aria-activedescendant');
}
function renderList() {
  const list = $('list');
  list.replaceChildren(...state.items.filter(matches).map((r) => rowEl(r, false)));
  syncActiveDescendant();
  updateEmpty();
}
function updateEmpty() {
  const total = state.items.length, shown = $('list').children.length;
  $('count').textContent = state.filter ? `${shown} / ${total}` : String(total);
  $('empty').hidden = total > 0;
  $('noMatch').hidden = !(total > 0 && shown === 0);
  if (!$('noMatch').hidden) $('noMatchTitle').textContent = `No requests match "${$('filter').value.trim()}"`;
  $('clear').disabled = total === 0 && state.queue.length === 0;
  if (total === 0) {
    const cmd = `curl -X POST ${shQuote(base().href + 'hello')} -d '{"hi":1}' -H 'content-type: application/json'`;
    $('emptyCmd').textContent = cmd;
  }
}
function add(r, fresh = true) {
  if (state.byId.has(r.id)) return;
  state.items.unshift(r); state.byId.set(r.id, r);
  const list = $('list'), pane = list.parentElement;
  const anchored = pane.scrollTop > 4;
  if (state.items.length > MAX_ITEMS) {
    const old = state.items.pop(); state.byId.delete(old.id);
    list.querySelector(`[data-id="${CSS.escape(old.id)}"]`)?.remove();
    if (state.sel === old.id) { state.sel = null; syncActiveDescendant(); renderDetail(); }
  }
  const hit = matches(r);
  if (hit) {
    const li = rowEl(r, fresh && !anchored);
    const ref = anchored ? list.firstElementChild : null;
    const before = ref ? ref.getBoundingClientRect().top : 0;
    list.prepend(li);
    if (ref) {
      const delta = ref.getBoundingClientRect().top - before;
      if (delta) pane.scrollTop += delta;
    }
  }
  while (list.children.length > MAX_ITEMS) list.lastChild.remove();
  updateEmpty();
  if (!state.sel && hit) select(r.id, false);
}
function setItems(arr) {
  arr = arr.slice(0, MAX_ITEMS);
  state.items = arr; state.byId = new Map(arr.map((r) => [r.id, r]));
  if (state.sel && (!state.byId.has(state.sel) || !matches(state.byId.get(state.sel)))) state.sel = null;
  if (!state.sel && arr.length) {
    const firstVis = arr.find(matches);
    if (firstVis) state.sel = firstVis.id;
  }
  renderList(); renderDetail();
}

// ---------- detail ----------
function select(id, scroll = true) {
  const changed = state.sel !== id;
  state.sel = id;
  for (const li of $('list').children) {
    const on = li.dataset.id === id;
    li.setAttribute('aria-selected', String(on));
    if (on && scroll) li.scrollIntoView({ block: 'nearest' });
  }
  syncActiveDescendant();
  if (changed) $('panel').scrollTop = 0;
  renderDetail();
}
const cur = () => state.byId.get(state.sel);

function valCell(text, label = 'Value copied') {
  const s = String(text);
  return h('span', { class: 'val-wrap' },
    h('span', {}, s),
    h('button', {
      type: 'button', class: 'copy-mini', 'aria-label': `Copy ${s}`,
      onclick: (e) => { e.stopPropagation(); copy(s, label); }
    }, 'Copy'));
}

function table(rows, cols, key, copyCols = []) {
  const st = state.sort[key] || { col: -1, dir: 1 };
  const data = rows.slice();
  if (st.col >= 0) data.sort((a, b) => String(a[st.col]).localeCompare(String(b[st.col])) * st.dir);
  const ths = cols.map((c, i) => {
    const active = st.col === i;
    const ariaSort = active ? (st.dir > 0 ? 'ascending' : 'descending') : 'none';
    const indicator = active ? (st.dir > 0 ? ' \u25B2' : ' \u25BC') : '';
    return h('th', { scope: 'col', 'aria-sort': ariaSort },
      h('button', {
        type: 'button', class: 'th-btn', 'data-sort': `${key}:${i}`,
        onclick: () => {
          state.sort[key] = { col: i, dir: active ? -st.dir : 1 };
          renderPanel();
          $('panel').querySelector(`[data-sort="${key}:${i}"]`)?.focus();
        }
      }, c + indicator));
  });
  return h('table', {},
    h('thead', {}, h('tr', {}, ths)),
    h('tbody', {}, data.map((r) => h('tr', {}, r.map((c, ci) => h('td', {}, copyCols.includes(ci) ? valCell(c) : c))))));
}

function formatJSON(raw) {
  const str = String(raw);
  const tokens = str.match(/("(?:\\.|[^"\\])*")|true|false|null|-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?|[{}[\]:,]/g);
  if (!tokens) return str;
  const maxDepth = 64, maxOut = Math.max(512_000, str.length * 4);
  let out = '', depth = 0;
  for (let i = 0; i < tokens.length; i++) {
    const tok = tokens[i], next = tokens[i + 1];
    if (tok === '{' || tok === '[') {
      if ((tok === '{' && next === '}') || (tok === '[' && next === ']')) {
        out += tok + next;
        i++;
      } else {
        depth++;
        if (depth > maxDepth || out.length + depth * 2 + tok.length > maxOut) return str;
        out += tok + '\n' + '  '.repeat(depth);
      }
    } else if (tok === '}' || tok === ']') {
      depth = Math.max(0, depth - 1);
      if (out.length + depth * 2 + tok.length > maxOut) return str;
      out += '\n' + '  '.repeat(depth) + tok;
    } else if (tok === ':') {
      out += ': ';
    } else if (tok === ',') {
      if (out.length + depth * 2 + tok.length > maxOut) return str;
      out += ',\n' + '  '.repeat(depth);
    } else {
      if (out.length + tok.length > maxOut) return str;
      out += tok;
    }
    if (out.length > maxOut) return str;
  }
  return out;
}

function highlightJSON(text) {
  if (text.length > 100_000) return document.createTextNode(text);
  const frag = document.createDocumentFragment();
  const re = /("(?:\\.|[^"\\])*")(\s*:)?|\b(true|false)\b|\bnull\b|-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?/g;
  let last = 0, m;
  const span = (c, t) => h('span', { class: c }, t);
  while ((m = re.exec(text))) {
    if (m.index > last) frag.append(text.slice(last, m.index));
    if (m[1]) { frag.append(span(m[2] ? 't-k' : 't-s', m[1])); if (m[2]) frag.append(m[2]); }
    else if (m[3]) frag.append(span('t-b', m[0]));
    else if (m[0] === 'null') frag.append(span('t-z', m[0]));
    else frag.append(span('t-n', m[0]));
    last = re.lastIndex;
  }
  frag.append(text.slice(last));
  return frag;
}
function hexdump(bytes) {
  const out = [];
  for (let i = 0; i < Math.min(bytes.length, 512); i += 16) {
    const chunk = bytes.slice(i, i + 16);
    const hex = [...chunk].map((b) => b.toString(16).padStart(2, '0')).join(' ').padEnd(47);
    const asc = [...chunk].map((b) => (b >= 32 && b < 127 ? String.fromCharCode(b) : '.')).join('');
    out.push(`${i.toString(16).padStart(8, '0')}  ${hex}  ${asc}`);
  }
  return out.join('\n');
}

function bodyPanel(r) {
  const els = [];
  if (r.body_truncated) els.push(h('div', { class: 'note' }, `Body truncated at ${fmtBytes(r.body_size)}.`));
  if (r.body_incomplete) els.push(h('div', { class: 'note' }, `Body incomplete: reading it failed after ${fmtBytes(r.body_size)} (client disconnect or read timeout).`));
  const notes = els.length;
  if (r.form) {
    const f = r.form;
    const rows = Object.entries(f.fields || {}).flatMap(([k, vs]) => vs.map((v) => [k, v]));
    if (rows.length) els.push(h('div', { class: 'sub' }, 'Form fields'), table(rows, ['Field', 'Value'], 'form', [1]));
    if (f.files?.length) els.push(h('div', { class: 'sub' }, 'Files'),
      table(f.files.map((x) => [x.field, x.filename, fmtBytes(x.size), x.content_type || '']), ['Field', 'Filename', 'Size', 'Type'], 'files'));
  }
  if ('json' in r) {
    const shown = shownJSON(r);
    els.push(
      h('div', { class: 'tbar' },
        h('button', {
          type: 'button', class: 'btn', 'aria-pressed': String(state.rawBody),
          onclick: () => { state.rawBody = !state.rawBody; renderPanel(); }
        }, 'Raw'),
        h('button', { type: 'button', class: 'btn', onclick: () => copy(shown, 'Body copied') }, 'Copy body')),
      h('div', { class: 'sub' }, state.rawBody ? 'JSON (raw)' : 'JSON'),
      h('pre', { class: 'body' }, state.rawBody ? shown : highlightJSON(shown))
    );
  } else if (r.body) {
    els.push(
      h('div', { class: 'tbar' },
        h('button', { type: 'button', class: 'btn', onclick: () => copy(r.body, 'Body copied') }, 'Copy body')),
      h('div', { class: 'sub' }, 'Text'),
      h('pre', { class: 'body' }, r.body)
    );
  } else if (r.body_base64) {
    const bytes = b64bytes(r.body_base64);
    els.push(h('div', { class: 'sub' }, `Binary, ${fmtBytes(bytes.length)} (first 512 bytes)`), h('pre', { class: 'body' }, hexdump(bytes)),
      h('div', { class: 'tbar' },
        h('button', {
          type: 'button', class: 'btn', onclick: () => {
            const a = h('a', { href: URL.createObjectURL(new Blob([bytes])), download: `torrap-${r.id}.bin` });
            a.click(); setTimeout(() => URL.revokeObjectURL(a.href), 1000);
          }
        }, 'Download'),
        h('button', { type: 'button', class: 'btn', onclick: () => copy(r.body_base64, 'Base64 copied') }, 'Copy base64')));
  }
  if (els.length === notes) els.push(h('p', { class: 'r-time' }, 'No body.'));
  return els;
}

function renderPanel() {
  const r = cur(), p = $('panel');
  if (!r) return;
  let kids;
  switch (state.tab) {
    case 'headers': {
      const rows = Object.entries(r.headers || {}).flatMap(([k, vs]) => vs.map((v) => [k, v]));
      kids = [h('div', { class: 'tbar' }, h('button', { type: 'button', class: 'btn', onclick: () => copy(rows.map(([k, v]) => `${k}: ${v}`).join('\n'), 'Headers copied') }, 'Copy headers')),
        table(rows, ['Name', 'Value'], 'headers', [1])];
      break;
    }
    case 'query': {
      const rows = Object.entries(r.query || {}).flatMap(([k, vs]) => vs.map((v) => [k, v]));
      if (rows.length) {
        const f = full(r), qi = f.indexOf('?');
        const rawQ = qi >= 0 ? f.slice(qi + 1) : rows.map(([k, v]) => `${encodeURIComponent(k)}=${encodeURIComponent(v)}`).join('&');
        kids = [h('div', { class: 'tbar' }, h('button', { type: 'button', class: 'btn', onclick: () => copy(rawQ, 'Query copied') }, 'Copy query')),
          table(rows, ['Key', 'Value'], 'query', [1])];
      } else {
        kids = [h('p', { class: 'r-time' }, 'No query parameters.')];
      }
      break;
    }
    case 'body': kids = bodyPanel(r); break;
    case 'raw': kids = [h('div', { class: 'tbar' }, h('button', { type: 'button', class: 'btn', onclick: () => copy(rawOf(r), 'Raw copied') }, 'Copy raw')),
      h('pre', { class: 'body' }, rawOf(r))]; break;
    default: {
      const dl = h('dl', { class: 'kv' });
      const addRow = (k, v) => { if (v !== '' && v != null) dl.append(h('dt', {}, k), h('dd', {}, v instanceof Node ? v : String(v))); };
      addRow('Method', r.method);
      addRow('URL', r.url ? valCell(r.url, 'URL copied') : '');
      addRow('Client IP', r.client_ip);
      addRow('Forwarded for', r.forwarded_for);
      addRow('Remote addr', r.remote_addr);
      addRow('Time', h('span', {}, `${new Date(r.time).toLocaleString()} \u00b7 ${r.time} (`, h('span', { class: 'r-time', 'data-t': r.time }, ago(r.time)), ')'));
      addRow('Protocol', r.proto);
      addRow('Host', r.host);
      addRow('Body size', `${fmtBytes(r.body_size)}${r.body_truncated ? ' (truncated)' : ''}${r.body_incomplete ? ' (incomplete)' : ''}`);
      addRow('Content-Length', r.content_length);
      addRow('ID', r.id ? valCell(r.id, 'ID copied') : '');
      if (r.tls) { addRow('TLS version', r.tls.version); addRow('TLS cipher', r.tls.cipher_suite); addRow('TLS server name', r.tls.server_name); addRow('ALPN', r.tls.negotiated_protocol); }
      else addRow('TLS', 'no');
      kids = [dl];
    }
  }
  p.replaceChildren(...kids);
}
function setTabMeta(id, label, meta) {
  const b = $(id);
  if (!b) return;
  if (meta) b.replaceChildren(label, h('span', { class: 'tab-meta' }, meta));
  else b.replaceChildren(label);
}
function renderDetail() {
  const r = cur();
  $('noSel').hidden = !!r; $('sel').hidden = !r;
  if (!r) return;
  const m = $('dMethod'); m.textContent = r.method; m.className = `badge ${mcls(r.method)}`;
  $('dPath').textContent = full(r);
  const hdrCount = Object.values(r.headers || {}).reduce((n, vs) => n + vs.length, 0);
  const qryCount = Object.values(r.query || {}).reduce((n, vs) => n + vs.length, 0);
  const bodyMeta = 'json' in r ? 'JSON' : r.form ? 'Form' : (r.body_size > 0 ? fmtBytes(r.body_size) : '');
  setTabMeta('tab-headers', 'Headers', hdrCount > 0 ? String(hdrCount) : '');
  setTabMeta('tab-query', 'Query', qryCount > 0 ? String(qryCount) : '');
  setTabMeta('tab-body', 'Body', bodyMeta);
  for (const b of $('tabs').children) {
    const on = b.dataset.tab === state.tab;
    b.setAttribute('aria-selected', String(on));
    b.tabIndex = on ? 0 : -1;
    if (on) $('panel').setAttribute('aria-labelledby', b.id);
  }
  renderPanel();
}
function setTab(t) {
  if (state.tab !== t) $('panel').scrollTop = 0;
  state.tab = t;
  renderDetail();
}

function safePathSegs(pathname) {
  if (/%2f|%5c/i.test(pathname)) return null;
  const out = [];
  for (const raw of pathname.split('/')) {
    if (!raw) continue;
    let seg;
    try { seg = decodeURIComponent(raw); }
    catch {
      if (/^(?:\.|%2e){1,2}$/i.test(raw)) return null;
      seg = raw;
    }
    if (seg === '.' || seg === '..' || seg.includes('/') || seg.includes('\\')) return null;
    out.push(seg);
  }
  return out;
}
function hasPrefixSegs(segs, prefix) {
  return segs.length >= prefix.length && prefix.every((p, i) => segs[i] === p);
}

async function replay() {
  const r = cur(); if (!r || state.replaying) return;
  const skip = new Set(['host', 'content-length', 'connection', 'cookie']);
  const headers = new Headers();
  for (const [k, vs] of Object.entries(r.headers || {})) if (!skip.has(k.toLowerCase())) for (const v of vs) { try { headers.append(k, v); } catch { /* forbidden header */ } }
  const init = { method: r.method, headers, credentials: 'omit' };
  if (!['GET', 'HEAD'].includes(r.method) && (r.body || r.body_base64)) init.body = r.body_base64 ? bodyBytes(r) : r.body;
  const f = full(r);
  if (!f.startsWith('/')) { toast('Replay refused: request target is not a path', true); return; }
  // Validate raw path before URL parsing resolves dot-segments (e.g. /a/../b).
  const rawPath = f.split('?')[0].split('#')[0];
  if (!safePathSegs(rawPath)) { toast('Replay refused: path leaves the echo server', true); return; }
  // A leading '.' keeps the target a path under the mount point even for captured paths like '//host/...'.
  const target = new URL('.' + f, base());
  if (target.origin !== location.origin) { toast('Replay refused: target is not this server', true); return; }
  // Validate segment-by-segment so valid non-UTF-8 percent-encoded paths (e.g. /hook/%FF) replay cleanly,
  // while dot-segments, encoded slashes, mount escapes, and UI prefix paths remain strictly refused.
  const mountPath = base().pathname;
  const segs = safePathSegs(target.pathname);
  const mountSegs = safePathSegs(mountPath);
  const uiSegs = safePathSegs(new URL('./', location.href).pathname);
  const hitsUI = !uiSegs || (uiSegs.length > 0
    ? hasPrefixSegs(segs || [], uiSegs)
    : (!segs || segs.length === 0 || segs[0] === 'assets' || segs[0] === 'api'));
  if (!target.pathname.startsWith(mountPath) || !segs || !mountSegs || !hasPrefixSegs(segs, mountSegs) || hitsUI) {
    toast('Replay refused: path leaves the echo server', true); return;
  }
  init.redirect = 'manual'; // a redirect would lead to a target this check never saw
  const btn = $('aReplay');
  state.replaying = true;
  btn.disabled = true;
  btn.textContent = 'Replaying\u2026';
  try {
    const res = await fetch(target, init);
    if (res.type === 'opaqueredirect') { toast('Replayed: stopped at a redirect'); return; }
    const label = res.statusText ? `${res.status} ${res.statusText}` : String(res.status);
    toast(`Replayed: ${label}`);
  } catch (e) { toast(`Replay failed: ${e.message}`, true); }
  finally {
    state.replaying = false;
    btn.disabled = false;
    btn.textContent = 'Replay';
  }
}

// ---------- live connection ----------
let es, backoff = 1000, retryTimer, cdTimer, syncRetryTimer = null, booted = false;
function setConn(cls, text) { $('dot').className = `dot ${cls}`; $('connText').textContent = text; }
function incoming(r) {
  if (state.inflight && state.inflight.length < MAX_ITEMS) state.inflight.push(r);
  if (state.paused) {
    if (state.byId.has(r.id) || state.queue.some((q) => q.id === r.id)) return;
    while (state.queue.length >= MAX_ITEMS) state.queue.shift();
    state.queue.push(r);
    $('pause').textContent = `Resume (${state.queue.length})`;
    updateEmpty();
    return;
  }
  add(r);
}
function applyClear(seq) {
  if (!seq) {
    state.gen++;
    state.queue = [];
    setItems([]);
    if (state.paused) $('pause').textContent = 'Resume';
    return;
  }
  if (seq > state.clearSeq) state.clearSeq = seq;
  const keptItems = state.items.filter((r) => (seqMap.get(r) || 0) > state.clearSeq);
  state.queue = state.queue.filter((r) => (seqMap.get(r) || 0) > state.clearSeq);
  setItems(keptItems);
  if (state.paused) $('pause').textContent = state.queue.length ? `Resume (${state.queue.length})` : 'Resume';
  updateEmpty();
}
// load replaces the list with a server snapshot (or merges unseen requests into the paused queue).
// Sequence numbers keep out-of-order SSE events, snapshots, and clears strictly consistent.
async function load() {
  clearTimeout(syncRetryTimer); syncRetryTimer = null;
  const myLoad = ++state.loadSeq, gen = state.gen, seen = (state.inflight = []);
  let arr, snapSeq = 0;
  try {
    const res = await fetch('api/requests', { cache: 'no-store' });
    if (!res.ok) throw new Error(res.statusText);
    snapSeq = parseInt(res.headers.get('X-Torrap-Seq') || '0', 10);
    arr = (await res.json()) || [];
  } catch {
    if (myLoad === state.loadSeq && es && es.readyState === 1) {
      setConn('off', 'sync failed, retrying\u2026');
      syncRetryTimer = setTimeout(() => { if (myLoad === state.loadSeq) load().catch(() => {}); }, 2000);
    }
    return;
  } finally { if (state.inflight === seen) state.inflight = null; }
  if (myLoad !== state.loadSeq || gen !== state.gen || (snapSeq && snapSeq < state.clearSeq)) return;
  if (es && es.readyState === 1) setConn(state.paused ? '' : 'on', state.paused ? 'paused' : 'live');
  const qSeq = new Map(state.queue.map((r) => [r.id, seqMap.get(r) || 0]));
  for (const r of arr) {
    const known = qSeq.get(r.id);
    if (known) seqMap.set(r, known);
    else if (snapSeq && !seqMap.has(r)) seqMap.set(r, snapSeq);
  }
  if (state.clearSeq > 0) arr = arr.filter((r) => (seqMap.get(r) || snapSeq) > state.clearSeq);
  const ids = new Set(arr.map((r) => r.id));
  const liveSeen = seen.filter((r) => !ids.has(r.id)
    && (!snapSeq || (seqMap.get(r) || Infinity) > snapSeq)
    && (!state.clearSeq || (seqMap.get(r) || Infinity) > state.clearSeq));
  if (state.paused) {
    const qBefore = snapSeq ? state.queue.filter((r) => (seqMap.get(r) || 0) <= snapSeq) : [];
    const qAfter = snapSeq ? state.queue.filter((r) => (seqMap.get(r) || Infinity) > snapSeq) : state.queue;
    const merged = [], seenIds = new Set();
    for (const r of [...arr.slice().reverse(), ...qBefore, ...qAfter, ...liveSeen]) {
      if (state.byId.has(r.id) || seenIds.has(r.id)) continue;
      seenIds.add(r.id);
      merged.push(r);
    }
    state.queue = merged.slice(-MAX_ITEMS);
    $('pause').textContent = state.queue.length ? `Resume (${state.queue.length})` : 'Resume';
    updateEmpty();
    return;
  }
  state.queue = state.queue.filter((r) => !ids.has(r.id));
  const combined = [...liveSeen.slice().reverse(), ...arr];
  const want = initialHash;
  initialHash = '';
  if (want && combined.some((r) => r.id === want)) state.sel = want;
  setItems(combined);
  if (want && state.sel === want) {
    $('list').querySelector(`[data-id="${CSS.escape(want)}"]`)?.scrollIntoView({ block: 'nearest' });
  }
}
function connect() {
  clearTimeout(retryTimer); clearInterval(cdTimer); clearTimeout(syncRetryTimer); syncRetryTimer = null;
  es?.close();
  es = new EventSource('api/stream');
  es.onopen = () => {
    backoff = 1000;
    booted = true;
    setConn(state.paused ? '' : 'on', state.paused ? 'paused' : 'live');
    load().catch(() => {});
  };
  es.addEventListener('request', (e) => {
    try {
      const r = JSON.parse(e.data);
      const seq = parseInt(e.lastEventId, 10) || 0;
      if (seq && seq <= state.clearSeq) return;
      if (seq) seqMap.set(r, seq);
      incoming(r);
    } catch { /* ignore */ }
  });
  es.addEventListener('clear', (e) => {
    let seq = parseInt(e.lastEventId, 10) || 0;
    if (!seq) { try { seq = JSON.parse(e.data || '{}').seq || 0; } catch { /* ignore */ } }
    applyClear(seq);
  });
  es.onerror = () => {
    es.close();
    clearTimeout(syncRetryTimer); syncRetryTimer = null;
    if (!booted) { booted = true; load().catch(() => {}); }
    let left = Math.round(backoff / 1000);
    setConn('off', `disconnected, retry in ${left}s`);
    cdTimer = setInterval(() => { left = Math.max(0, left - 1); setConn('off', `disconnected, retry in ${left}s`); }, 1000);
    retryTimer = setTimeout(connect, backoff);
    backoff = Math.min(backoff * 2, 15000);
  };
}
function setPaused(p) {
  state.paused = p;
  $('pause').setAttribute('aria-pressed', String(p));
  if (!p) { const q = state.queue; state.queue = []; q.forEach((r) => add(r)); updateEmpty(); }
  $('pause').textContent = p ? 'Resume' : 'Pause';
  setConn(es && es.readyState === 1 ? (p ? '' : 'on') : 'off', p ? 'paused' : (es && es.readyState === 1 ? 'live' : 'connecting'));
}

// ---------- transforms ----------
function transformEnabled() { return transformMode === 'edit' || transformMode === 'select'; }
function editTransforms() { return transformMode === 'edit'; }
function selectedTransform() { return transforms.draft || transforms.rules.find((rule) => rule.id === transforms.selected); }
function transformBody() {
  const text = $('transformInput').value.trim();
  if (text) {
    try { return JSON.parse(text); }
    catch { throw new Error('Preview input must be valid JSON'); }
  }
  const request = cur();
  if (!request || !('json' in request)) throw new Error('Select a captured JSON request or paste JSON input');
  return request.json;
}
async function transformAPI(path, init = {}) {
  const headers = new Headers(init.headers || {});
  if (manageToken) headers.set('X-Torrap-Manage', manageToken);
  if (init.body != null) headers.set('Content-Type', 'application/json');
  const response = await fetch(`api/transforms${path}`, { ...init, headers, cache: 'no-store', redirect: 'error' });
  let payload = null;
  try { payload = await response.json(); } catch { /* an empty successful response is allowed */ }
  if (!response.ok) throw new Error(payload?.error || `${response.status} ${response.statusText}`);
  return payload;
}
function ruleFromForm() {
  return {
    id: $('transformID').value.trim(),
    method: $('transformMethod').value.trim().toUpperCase(),
    path: $('transformPath').value.trim(),
    regex: $('transformRegex').checked,
    active: $('transformActive').checked,
    destination: $('transformDestination').value.trim(),
    script: $('transformScript').value
  };
}
function setTransformForm(rule) {
  $('noTransform').hidden = !!rule;
  $('transformForm').hidden = !rule;
  $('transformPreview').hidden = !rule;
  if (!rule) return;
  $('transformID').value = rule.id || '';
  $('transformMethod').value = rule.method || 'POST';
  $('transformPath').value = rule.path || '/';
  $('transformRegex').checked = !!rule.regex;
  $('transformActive').checked = !!rule.active;
  $('transformDestination').value = rule.destination || '';
  $('transformDestinationRow').hidden = !editTransforms() && !rule.destination;
  $('transformScript').value = rule.script || TRANSFORM_SCRIPT;
  $('transformHint').textContent = editTransforms()
    ? 'Trusted local scripts run with Bun. Define function transform(body) and return a JSON value.'
    : 'This operator-defined transform runs with Bun. You can inspect and apply it.';
  for (const control of $('transformForm').querySelectorAll('input, textarea')) control.disabled = !editTransforms();
  if (editTransforms() && !transforms.draft) $('transformID').disabled = true;
  $('newTransform').hidden = !editTransforms();
  if (editTransforms()) {
    const actions = $('transformActions');
    actions.replaceChildren(h('button', { type: 'submit', class: 'btn' }, 'Save'));
    if (!transforms.draft) actions.append(h('button', { type: 'button', class: 'btn danger', onclick: deleteTransform }, 'Delete'));
    $('sendTransform').hidden = !!transforms.draft;
  } else {
    $('transformActions').replaceChildren(h('button', {
      type: 'button', class: 'btn', 'aria-pressed': String(!!rule.active), onclick: () => selectTransformRule(rule)
    }, rule.active ? 'Applied' : 'Apply to matching requests'));
    $('sendTransform').hidden = true;
  }
}
function renderTransformRules() {
  const list = $('transformList');
  $('newTransform').hidden = !editTransforms();
  list.replaceChildren(...transforms.rules.map((rule) => h('button', {
    type: 'button', class: 'transform-rule', role: 'option', 'aria-selected': String(rule.id === transforms.selected),
    onclick: () => { transforms.draft = null; transforms.selected = rule.id; $('transformOutput').hidden = true; renderTransformRules(); }
  },
    h('span', { class: 'transform-rule-name' }, rule.id),
    h('span', { class: 'transform-rule-status' }, rule.active ? 'applied' : ''),
    h('span', { class: 'transform-rule-path' }, `${rule.method || '*'} ${rule.regex ? 'regex ' : ''}${rule.path || '/'}`)
  )));
  setTransformForm(selectedTransform());
}
function renderTransformResults() {
  const list = $('transformResultList');
  if (!transforms.results.length) { list.replaceChildren(h('p', { class: 'r-time' }, 'No deliveries yet.')); return; }
  list.replaceChildren(...transforms.results.map((result) => {
    const label = [result.status ? `HTTP ${result.status}` : '', result.error].filter(Boolean).join(' · ');
    const rule = typeof result.rule === 'string' ? result.rule : (result.rule?.id || 'transform');
    return h('div', { class: `delivery ${result.error ? 'delivery-err' : 'delivery-ok'}` }, `${rule} · ${label}`, result.id ? ` · request ${result.id}` : '');
  }));
}
async function loadTransforms() {
  if (!transformEnabled() || transforms.loading) return;
  transforms.loading = true;
  $('refreshTransforms').disabled = true;
  try {
    const [rules, results] = await Promise.all([transformAPI(''), transformAPI('/results')]);
    transforms.rules = Array.isArray(rules) ? rules : (rules?.rules || []);
    transforms.results = Array.isArray(results) ? results : (results?.results || []);
    transforms.draft = null;
    if (!selectedTransform()) transforms.selected = transforms.rules[0]?.id || null;
    renderTransformRules(); renderTransformResults();
  } catch (error) { toast(`Transforms unavailable: ${error.message}`, true); }
  finally { transforms.loading = false; $('refreshTransforms').disabled = false; }
}
function freshTransform() {
  const used = new Set(transforms.rules.map((rule) => rule.id));
  let number = transforms.rules.length + 1;
  while (used.has(`transform-${number}`)) number++;
  const rule = { id: `transform-${number}`, method: 'POST', path: '/', regex: false, active: false, destination: '', script: TRANSFORM_SCRIPT };
  transforms.draft = rule; transforms.selected = null;
  renderTransformRules();
}
async function saveTransform(event) {
  event.preventDefault();
  const rule = ruleFromForm();
  if (transforms.draft && transforms.rules.some((saved) => saved.id === rule.id)) { toast('A transform already uses this ID', true); return; }
  if (!rule.id || !rule.method || !rule.path || !rule.script) { toast('Rule ID, method, path, and script are required', true); return; }
  try {
    await transformAPI('', { method: transforms.draft ? 'POST' : 'PUT', body: JSON.stringify(rule) });
    transforms.selected = rule.id;
    toast('Transform saved');
    await loadTransforms();
  } catch (error) { toast(`Save failed: ${error.message}`, true); }
}
async function deleteTransform() {
  const rule = selectedTransform();
  if (!rule) return;
  if (transforms.draft) { toast('Save the new transform before deleting it', true); return; }
  try {
    await transformAPI(`/${encodeURIComponent(rule.id)}`, { method: 'DELETE' });
    transforms.selected = null;
    toast('Transform deleted');
    await loadTransforms();
  } catch (error) { toast(`Delete failed: ${error.message}`, true); }
}
async function selectTransformRule(rule) {
  try {
    await transformAPI(`/${encodeURIComponent(rule.id)}/select`, { method: 'POST', body: JSON.stringify({ active: !rule.active }) });
    toast(rule.active ? 'Transform removed' : 'Transform applied');
    await loadTransforms();
  } catch (error) { toast(`Selection failed: ${error.message}`, true); }
}
async function previewTransform(send) {
  const rule = selectedTransform();
  if (!rule) return;
  if (send && (transforms.draft || Object.entries(ruleFromForm()).some(([key, value]) => rule[key] !== value))) {
    toast('Save your changes before sending this transform', true); return;
  }
  let body;
  try { body = transformBody(); }
  catch (error) { toast(error.message, true); return; }
  const output = $('transformOutput');
  try {
    const endpoint = send ? `/${encodeURIComponent(rule.id)}/send` : '/preview';
    const payload = send ? { body } : (editTransforms() ? { rule: ruleFromForm(), body } : { rule: { id: rule.id }, body });
    const result = await transformAPI(endpoint, { method: 'POST', body: JSON.stringify(payload) });
    if (send) {
      const status = Number(result?.status || 0);
      toast(status >= 200 && status < 300 ? `Sent: HTTP ${status}` : `Delivery failed${status ? `: HTTP ${status}` : ''}`, !(status >= 200 && status < 300));
      await loadTransforms();
      return;
    }
    output.textContent = JSON.stringify(result, null, 2);
    output.hidden = false;
  } catch (error) { toast(`${send ? 'Send' : 'Preview'} failed: ${error.message}`, true); }
}
async function discoverTransformMode() {
  if (!manageToken) return;
  try {
    const response = await fetch('api/transforms/mode', {
      headers: { 'X-Torrap-Manage': manageToken }, cache: 'no-store', redirect: 'error'
    });
    if (!response.ok) return;
    const result = await response.json();
    if (result?.mode === 'edit' || result?.mode === 'select') transformMode = result.mode;
  } catch { /* the normal UI works without transform management */ }
}
async function openTransforms() {
  const dialog = $('transformsDlg');
  if (!dialog.open) dialog.showModal();
  $('transformsMode').textContent = editTransforms()
    ? 'Create and update trusted local Bun transforms.'
    : 'Inspect predefined transforms and choose which paths use them.';
  await loadTransforms();
}

// ---------- theme ----------
function applyTheme(t) { if (t) document.documentElement.dataset.theme = t; else delete document.documentElement.dataset.theme; }
function toggleTheme() {
  const dark = document.documentElement.dataset.theme
    ? document.documentElement.dataset.theme === 'dark' : !matchMedia('(prefers-color-scheme: light)').matches;
  const next = dark ? 'light' : 'dark';
  try { localStorage.setItem('torrap-theme', next); } catch { /* storage unavailable */ }
  applyTheme(next);
}
try { applyTheme(localStorage.getItem('torrap-theme')); } catch { /* storage unavailable */ }

// ---------- split resizer ----------
function rootRule() {
  for (const sheet of document.styleSheets) {
    try {
      for (const rule of sheet.cssRules) {
        if (rule.selectorText === ':root') return rule;
      }
    } catch { /* ignore inaccessible sheets */ }
  }
  return null;
}
// Update the external :root CSSRule via CSSOM instead of inline styles
// so the app remains strictly compliant with `style-src 'self'` CSP.
function setListWidth(px) {
  const rule = rootRule();
  if (!rule) return null;
  const resizer = $('resizer');
  if (px == null) {
    rule.style.setProperty('--list-w', DEFAULT_LIST_W);
    resizer?.setAttribute('aria-valuenow', '38');
    return null;
  }
  const maxW = Math.max(240, Math.floor(window.innerWidth * 0.7));
  const clamped = Math.round(Math.min(maxW, Math.max(240, px)));
  rule.style.setProperty('--list-w', `${clamped}px`);
  const pct = Math.min(70, Math.max(15, Math.round((clamped / Math.max(1, window.innerWidth)) * 100)));
  resizer?.setAttribute('aria-valuenow', String(pct));
  return clamped;
}
(function initResizer() {
  const resizer = $('resizer'), split = resizer?.parentElement;
  if (!resizer || !split) return;
  const save = (px) => {
    try {
      if (px == null) localStorage.removeItem('torrap-split');
      else localStorage.setItem('torrap-split', String(px));
    } catch { /* storage unavailable */ }
  };
  try {
    const saved = parseInt(localStorage.getItem('torrap-split'), 10);
    if (Number.isFinite(saved) && saved >= 240) setListWidth(saved);
  } catch { /* storage unavailable */ }

  let dragging = false, pointerId = null;
  const stopDrag = () => {
    if (!dragging) return;
    dragging = false;
    resizer.classList.remove('drag');
    if (pointerId != null) {
      try { if (resizer.hasPointerCapture(pointerId)) resizer.releasePointerCapture(pointerId); } catch { /* ignore */ }
      pointerId = null;
    }
  };
  resizer.addEventListener('pointerdown', (e) => {
    if (e.button !== 0 || dragging) return;
    dragging = true;
    pointerId = e.pointerId;
    resizer.classList.add('drag');
    try { resizer.setPointerCapture(e.pointerId); } catch { /* ignore */ }
    e.preventDefault();
  });
  resizer.addEventListener('pointermove', (e) => {
    if (!dragging || e.pointerId !== pointerId) return;
    const w = setListWidth(e.clientX - split.getBoundingClientRect().left);
    if (w != null) save(w);
  });
  resizer.addEventListener('pointerup', (e) => { if (dragging && e.pointerId === pointerId) stopDrag(); });
  resizer.addEventListener('pointercancel', (e) => { if (dragging && e.pointerId === pointerId) stopDrag(); });
  resizer.addEventListener('lostpointercapture', (e) => { if (dragging && e.pointerId === pointerId) stopDrag(); });
  window.addEventListener('blur', stopDrag);
  resizer.addEventListener('dblclick', () => { setListWidth(null); save(null); });
  resizer.addEventListener('keydown', (e) => {
    if (e.key !== 'ArrowLeft' && e.key !== 'ArrowRight') return;
    e.preventDefault();
    const curW = split.firstElementChild.getBoundingClientRect().width;
    const step = e.shiftKey ? 48 : 16;
    const w = setListWidth(curW + (e.key === 'ArrowRight' ? step : -step));
    if (w != null) save(w);
  });
})();

// ---------- wiring ----------
function onFilterChange() {
  state.filter = $('filter').value.trim().toLowerCase();
  renderList();
  const list = $('list');
  if (state.filter && !list.firstElementChild) {
    if (state.sel != null) {
      state.sel = null;
      syncActiveDescendant();
      renderDetail();
    }
    return;
  }
  if (state.sel && !list.querySelector(`[data-id="${CSS.escape(state.sel)}"]`) && list.firstElementChild) {
    select(list.firstElementChild.dataset.id, false);
  } else if (!state.sel && list.firstElementChild) {
    select(list.firstElementChild.dataset.id, false);
  } else {
    syncActiveDescendant();
  }
}
$('filter').addEventListener('input', onFilterChange);
$('clearFilter').addEventListener('click', () => {
  $('filter').value = '';
  onFilterChange();
  $('filter').focus();
});
$('pause').addEventListener('click', () => setPaused(!state.paused));
$('clear').addEventListener('click', async () => {
  try {
    const res = await fetch('api/requests', { method: 'DELETE' });
    if (!res.ok) throw new Error(`${res.status} ${res.statusText}`);
    const seq = parseInt(res.headers.get('X-Torrap-Seq') || '0', 10);
    applyClear(seq);
  } catch (e) { toast(`Clear failed: ${e.message}`, true); }
});
$('theme').addEventListener('click', toggleTheme);
$('help').addEventListener('click', () => $('helpDlg').showModal());
$('transforms').addEventListener('click', openTransforms);
$('refreshTransforms').addEventListener('click', loadTransforms);
$('newTransform').addEventListener('click', freshTransform);
$('transformForm').addEventListener('submit', saveTransform);
$('previewTransform').addEventListener('click', () => previewTransform(false));
$('sendTransform').addEventListener('click', () => previewTransform(true));
$('aCurl').addEventListener('click', () => cur() && copy(curlOf(cur()), 'curl copied'));
$('aJson').addEventListener('click', () => cur() && copy(recordJSON(cur()), 'JSON copied'));
$('aReplay').addEventListener('click', replay);
$('emptyCopy').addEventListener('click', () => copy($('emptyCmd').textContent, 'Command copied'));
$('tabs').addEventListener('click', (e) => { const t = e.target.closest('[data-tab]'); if (t) setTab(t.dataset.tab); });
$('tabs').addEventListener('keydown', (e) => {
  let idx = TABS.indexOf(state.tab);
  if (e.key === 'ArrowRight') idx = (idx + 1) % TABS.length;
  else if (e.key === 'ArrowLeft') idx = (idx - 1 + TABS.length) % TABS.length;
  else if (e.key === 'Home') idx = 0;
  else if (e.key === 'End') idx = TABS.length - 1;
  else return;
  e.preventDefault();
  setTab(TABS[idx]);
  $(`tab-${TABS[idx]}`)?.focus();
});
$('list').addEventListener('keydown', (e) => {
  const rows = [...$('list').children];
  if (!rows.length) return;
  if (e.key === 'Home') { e.preventDefault(); select(rows[0].dataset.id); }
  else if (e.key === 'End') { e.preventDefault(); select(rows[rows.length - 1].dataset.id); }
});

function move(d) {
  const rows = [...$('list').children]; if (!rows.length) return;
  const i = rows.findIndex((li) => li.dataset.id === state.sel);
  select(rows[Math.min(rows.length - 1, Math.max(0, i + d))].dataset.id);
}
document.addEventListener('keydown', (e) => {
  if (e.ctrlKey || e.metaKey || e.altKey || $('transformsDlg').open) return;
  const typing = /^(INPUT|TEXTAREA|SELECT)$/.test(e.target.tagName) || e.target.isContentEditable;
  if (e.key === 'Escape') {
    if (typing || state.filter) { $('filter').value = ''; $('filter').blur(); onFilterChange(); }
    return;
  }
  if (typing || $('helpDlg').open) return;
  if (e.key === 'j' || e.key === 'ArrowDown') { e.preventDefault(); move(1); }
  else if (e.key === 'k' || e.key === 'ArrowUp') { e.preventDefault(); move(-1); }
  else if (e.key === '/') { e.preventDefault(); $('filter').focus(); }
  else if (e.key === 'c' && cur()) copy(curlOf(cur()), 'curl copied');
  else if (e.key === 'b' && cur()) {
    const t = bodyTextOf(cur());
    if (t) copy(t, cur().body_base64 ? 'Base64 copied' : 'Body copied');
    else toast('No body to copy');
  }
  else if (e.key === 'r' && cur()) replay();
  else if (e.key === 'p') setPaused(!state.paused);
  else if (e.key === '?') $('helpDlg').showModal();
  else if (/^[1-5]$/.test(e.key)) setTab(TABS[+e.key - 1]);
});

function tickTimes() {
  for (const el of document.querySelectorAll('.r-time[data-t]')) {
    const next = ago(el.dataset.t);
    if (el.textContent !== next) el.textContent = next;
  }
}
let timeTimer = null;
function syncTimeTimer() {
  if (document.hidden) {
    clearInterval(timeTimer);
    timeTimer = null;
  } else {
    tickTimes();
    if (!timeTimer) timeTimer = setInterval(tickTimes, 1000);
  }
}
document.addEventListener('visibilitychange', syncTimeTimer);
syncTimeTimer();

updateEmpty();
discoverTransformMode().finally(() => { $('transforms').hidden = !transformEnabled(); });
connect();
