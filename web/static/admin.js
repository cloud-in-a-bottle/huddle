import { icons } from '/static/icons.js';

const $ = (id) => document.getElementById(id);

function h(tag, attrs = {}, ...children) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
    else if (k === 'class') el.className = v;
    else if (k === 'html') el.innerHTML = v;
    else if (v === true) el.setAttribute(k, '');
    else if (v !== false && v != null) el.setAttribute(k, v);
  }
  for (const c of children.flat()) if (c != null) el.append(c);
  return el;
}

async function api(method, path, body) {
  const resp = await fetch(path, {
    method,
    headers: body ? { 'Content-Type': 'application/json' } : {},
    body: body ? JSON.stringify(body) : undefined,
  });
  if (!resp.ok) {
    const err = await resp.json().catch(() => ({}));
    throw new Error(err.error || `${resp.status}`);
  }
  return resp.status === 204 ? null : resp.json();
}

const joinLink = (room) => `${location.origin}/j/${room.secret}`;

function fmtSize(n) {
  if (n == null) return '';
  const units = ['B', 'KB', 'MB', 'GB'];
  let i = 0;
  while (n >= 1024 && i < units.length - 1) { n /= 1024; i++; }
  return `${n.toFixed(i ? 1 : 0)} ${units[i]}`;
}

function fmtDuration(ms) {
  const s = Math.round(ms / 1000);
  const m = Math.floor(s / 60);
  return m >= 60 ? `${Math.floor(m / 60)}h ${m % 60}m` : `${m}m ${String(s % 60).padStart(2, '0')}s`;
}

function guarded(fn) {
  return async (e) => {
    const btn = e?.currentTarget;
    if (btn) btn.disabled = true;
    try { await fn(e); } catch (err) { alert(err.message || err); } finally { if (btn) btn.disabled = false; }
    await refresh();
  };
}

function renderRooms(rooms) {
  const box = $('rooms');
  box.replaceChildren();
  if (!rooms.length) {
    box.append(h('p', { class: 'empty' }, 'No rooms yet.'));
    return;
  }
  for (const room of rooms) {
    const link = h('input', { type: 'text', value: joinLink(room), readonly: true, 'aria-label': 'Join link', onfocus: (e) => e.target.select() });
    const copyBtn = h('button', { class: 'btn', type: 'button', html: `${icons.copy} Copy link`, onclick: async () => {
      try { await navigator.clipboard.writeText(link.value); copyBtn.textContent = 'Copied'; } catch { link.select(); }
      setTimeout(() => { copyBtn.innerHTML = `${icons.copy} Copy link`; }, 1500);
    } });
    const recording = !!room.recording_id;
    box.append(h('div', { class: 'card' },
      h('div', { class: 'row' },
        h('span', { class: 'room-name grow' }, room.name),
        room.participants ? h('span', { class: 'pill live' }, `${room.participants} in call`) : h('span', { class: 'pill' }, 'empty'),
        recording ? h('span', { class: 'rec-badge' }, 'REC') : null,
        h('label', { class: 'toggle' },
          h('input', { type: 'checkbox', checked: room.auto_record, onchange: guarded((e) => api('PATCH', `/api/rooms/${room.id}`, { auto_record: e.target.checked })) }),
          'Record automatically'),
      ),
      h('div', { class: 'link-box' }, link, copyBtn, h('a', { class: 'btn primary', href: `/j/${room.secret}`, target: '_blank', rel: 'noopener' }, 'Join')),
      h('div', { class: 'row', style: null },
        h('span', { class: 'grow' }),
        h('button', { class: `btn small ${recording ? 'danger' : ''}`, type: 'button', onclick: guarded(() => api('POST', `/api/rooms/${room.id}/recording`, { on: !recording })) },
          recording ? 'Stop recording' : 'Start recording'),
        h('button', { class: 'btn small', type: 'button', onclick: guarded(async () => {
          if (confirm('Make a new link? The current link stops working; people already in the call stay.')) await api('POST', `/api/rooms/${room.id}/rotate-link`);
        }) }, 'New link'),
        h('button', { class: 'btn small', type: 'button', onclick: guarded(async () => {
          const name = prompt('Room name', room.name);
          if (name && name.trim()) await api('PATCH', `/api/rooms/${room.id}`, { name: name.trim() });
        }) }, 'Rename'),
        h('button', { class: 'btn small', type: 'button', onclick: guarded(async () => {
          if (confirm(`Delete "${room.name}"? Anyone in the call is disconnected. Recordings are kept.`)) await api('DELETE', `/api/rooms/${room.id}`);
        }) }, 'Delete'),
      ),
    ));
  }
}

function copyButton(input) {
  const btn = h('button', { class: 'btn small', type: 'button', html: `${icons.copy} Copy`, onclick: async () => {
    try { await navigator.clipboard.writeText(input.value); btn.textContent = 'Copied'; } catch { input.select(); }
    setTimeout(() => { btn.innerHTML = `${icons.copy} Copy`; }, 1500);
  } });
  return btn;
}

function shareBox(rec) {
  const link = h('input', { type: 'text', value: `${location.origin}/r/${rec.share_secret}`, readonly: true, 'aria-label': 'Share link', onfocus: (e) => e.target.select() });
  return h('div', { class: 'share-box' },
    link,
    copyButton(link),
    h('button', { class: 'btn small', type: 'button', onclick: guarded(async () => {
      if (confirm('Stop sharing? The link stops working for everyone who has it.')) await api('DELETE', `/api/recordings/${rec.id}/share`);
    }) }, 'Stop sharing'),
  );
}

function renderRecordings(recs) {
  const box = $('recordings');
  box.replaceChildren();
  if (!recs.length) {
    box.append(h('p', { class: 'empty' }, 'No recordings yet.'));
    return;
  }
  for (const rec of recs) {
    const started = new Date(rec.started_at);
    const ended = rec.ended_at ? new Date(rec.ended_at) : null;
    const tracks = rec.manifest?.tracks || [];
    const status = rec.active ? h('span', { class: 'rec-badge' }, 'REC')
      : h('span', { class: 'pill' }, ended ? fmtDuration(ended - started) : 'unfinished');
    const fileURL = (f) => `/recordings/${rec.id}/files/${encodeURIComponent(f)}`;
    box.append(h('div', { class: 'card' },
      h('div', { class: 'row' },
        h('span', { class: 'room-name grow' }, rec.room_name, h('span', { class: 'muted' }, ` · ${started.toLocaleString()}`)),
        status,
        ended ? h('a', { class: 'btn small primary', href: `/recordings/${rec.id}`, target: '_blank', rel: 'noopener' }, 'Watch') : null,
        ended && !rec.share_secret ? h('button', { class: 'btn small', type: 'button', onclick: guarded(() => api('POST', `/api/recordings/${rec.id}/share`)) }, 'Share link') : null,
        h('a', { class: 'btn small', href: `/recordings/${rec.id}/archive.zip` }, 'Download all'),
        h('a', { class: 'btn small', href: fileURL('manifest.json') }, 'manifest.json'),
        rec.active ? null : h('button', { class: 'btn small', type: 'button', onclick: guarded(async () => {
          if (confirm('Delete this recording and its files?')) await api('DELETE', `/api/recordings/${rec.id}`);
        }) }, 'Delete'),
      ),
      rec.share_secret ? shareBox(rec) : null,
      rec.error ? h('p', { class: 'error' }, rec.error) : null,
      tracks.length ? h('ul', { class: 'tracks' }, tracks.map((t) => h('li', {},
        h('span', { class: 'grow' }, `${t.participant_name || t.participant_identity} · ${t.source.replace('_', ' ')}`),
        h('span', { class: 'muted' }, t.error ? t.error : `+${fmtDuration(t.start_offset_ms)} · ${fmtDuration(t.duration_ms)} · ${fmtSize(rec.sizes[t.file])}`),
        rec.sizes[t.file] != null ? h('a', { href: fileURL(t.file) }, t.file) : null,
      ))) : h('p', { class: 'muted' }, 'No tracks recorded yet.'),
    ));
  }
}

let refreshing = false;
async function refresh() {
  if (refreshing) return;
  refreshing = true;
  try {
    const [rooms, recs] = await Promise.all([api('GET', '/api/rooms'), api('GET', '/api/recordings')]);
    renderRooms(rooms);
    renderRecordings(recs);
  } catch (err) {
    console.error(err);
  } finally {
    refreshing = false;
  }
}

$('create-form').onsubmit = guarded(async (e) => {
  e.preventDefault();
  await api('POST', '/api/rooms', { name: $('new-name').value.trim(), auto_record: $('new-auto').checked });
  $('new-name').value = '';
  $('new-auto').checked = false;
});

refresh();
// Keep participant counts and recording state fresh, but don't redraw while the owner is typing in the list.
setInterval(() => { if (!document.activeElement?.closest('#rooms input, #recordings')) refresh(); }, 5000);
