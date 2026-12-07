// Plays a recording's separate per-track files back together.
//
// Each track (a camera, a microphone, a screen share) is its own media element. A master clock runs on the session
// timeline; every element is kept at (clock - its start offset), shown only while that falls inside the track, and
// nudged with small playbackRate changes (or a seek, for big jumps) when it drifts. If any element that should be
// playing runs out of data, the clock waits for it, so audio and video stay together.
import { icons } from '/static/icons.js';

const $ = (id) => document.getElementById(id);
const parts = location.pathname.split('/').filter(Boolean);
const shared = parts[0] === 'r';
const apiURL = shared
  ? `/api/shared/${encodeURIComponent(parts[1] || '')}`
  : `/api/recordings/${encodeURIComponent(parts[1] || '')}/view`;

const HARD_DRIFT = 0.3;  // seconds: beyond this, seek
const SOFT_DRIFT = 0.04; // seconds: beyond this, adjust playbackRate
const MAX_WAIT = 5000;   // ms: stop holding playback for a track that will not load

let total = 0;           // seconds
let media = [];          // {track, el, start, end, tile?}
let playing = false;
let buffering = false;
let rate = 1;
let base = 0;            // clock value when last (re)started
let baseAt = 0;          // performance.now() at that moment
let scrubbing = false;
let people = new Map(); // identity -> {name, tile}
let chat = [];           // {offset_ms, name, text}, in send order
let chatShown = -1;      // how many messages are currently revealed

const clock = () => (playing && !buffering ? Math.min(total, base + ((performance.now() - baseAt) / 1000) * rate) : base);

function setClock(t) {
  base = Math.max(0, Math.min(total, t));
  baseAt = performance.now();
}

function fmt(sec) {
  sec = Math.max(0, Math.floor(sec));
  const h = Math.floor(sec / 3600);
  const m = Math.floor((sec % 3600) / 60);
  const s = String(sec % 60).padStart(2, '0');
  return h ? `${h}:${String(m).padStart(2, '0')}:${s}` : `${m}:${s}`;
}

function initials(name) {
  const p = name.trim().split(/\s+/).filter(Boolean);
  return ((p[0]?.[0] || '?') + (p.length > 1 ? p[p.length - 1][0] : '')).toUpperCase();
}

function makeTile(label, cls) {
  const el = document.createElement('div');
  el.className = `tile ${cls}`;
  el.innerHTML = '<div class="avatar"><span></span></div><div class="label"><span class="name"></span></div>';
  el.querySelector('.avatar span').textContent = initials(label);
  el.querySelector('.name').textContent = label;
  return el;
}

async function load() {
  let resp;
  try {
    resp = await fetch(apiURL);
  } catch {
    return fail('Cannot reach the server', '');
  }
  const body = await resp.json().catch(() => ({}));
  if (!resp.ok) return fail(resp.status === 404 ? 'Link not valid' : 'Recording not available', body.error || '');

  total = body.duration_ms / 1000;
  document.title = `${body.room_name} · Recording`;
  $('title').textContent = body.room_name;
  $('subtitle').textContent = new Date(body.started_at).toLocaleString();
  $('total').textContent = fmt(total);
  if (body.download_url) {
    $('download').href = body.download_url;
    $('download').hidden = false;
  }
  if (!body.tracks.length) return fail('Nothing was recorded', 'This recording has no playable tracks.');

  chat = [...(body.chat || [])].sort((a, b) => a.offset_ms - b.offset_ms);
  if (chat.length) {
    $('btn-chat').hidden = false;
    $('chat').hidden = window.innerWidth < 760;
  }

  // One tile per participant for their camera(s), one per screen share; audio elements are not shown.
  for (const t of body.tracks) {
    const name = t.participant_name || t.participant_identity;
    if (!people.has(t.participant_identity)) people.set(t.participant_identity, { name, tile: makeTile(name, 'camera') });
  }
  for (const t of body.tracks) {
    const isVideo = t.kind === 'video';
    const el = document.createElement(isVideo ? 'video' : 'audio');
    el.src = t.url;
    el.preload = 'auto';
    el.playsInline = true;
    el.hidden = true;
    const entry = { track: t, el, start: t.offset_ms / 1000, end: (t.offset_ms + t.duration_ms) / 1000 };
    if (isVideo && t.source === 'screen_share') {
      entry.tile = makeTile(`${people.get(t.participant_identity).name} · screen`, 'screen');
      entry.tile.prepend(el);
    } else if (isVideo) {
      entry.tile = people.get(t.participant_identity).tile;
      entry.tile.prepend(el);
    } else {
      document.body.append(el);
    }
    media.push(entry);
  }
  // Video carries no audio of its own; keep it muted so only the audio elements make sound.
  for (const m of media) if (m.track.kind === 'video') m.el.muted = true;
  layout(0);
  render();
  requestAnimationFrame(loop);
}

function fail(title, sub) {
  $('viewer').hidden = true;
  $('error').hidden = false;
  $('error-title').textContent = title;
  $('error-sub').textContent = sub;
}

let lastLayoutKey = '';
function layout(t) {
  const list = [...people.values()];
  const screens = media.filter((m) => m.tile && m.track.source === 'screen_share' && t >= m.start && t < m.end);
  const focused = screens.length ? screens[screens.length - 1] : null;
  const strip = [...screens.filter((s) => s !== focused).map((s) => s.tile), ...list.map((p) => p.tile)];
  const key = `${focused ? focused.track.url : ''}|${strip.length}`;
  if (key === lastLayoutKey) return;
  lastLayoutKey = key;
  $('stage').classList.toggle('has-focus', !!focused);
  $('focus').replaceChildren(...(focused ? [focused.tile] : []));
  $('grid').replaceChildren(...strip);
  const n = strip.length;
  const grid = $('grid');
  const wide = grid.clientWidth > grid.clientHeight * 1.2;
  let cols = Math.ceil(Math.sqrt(n));
  if (!wide && n > 1) cols = Math.max(1, Math.floor(Math.sqrt(n)));
  grid.style.setProperty('--cols', focused ? 1 : String(cols));
}

function loop() {
  const t = clock();
  if (playing && t >= total) {
    pause();
    setClock(total);
  }
  let starved = false;
  const running = playing && !buffering;
  for (const m of media) {
    const local = t - m.start;
    const active = local >= 0 && t < m.end;
    m.el.hidden = !active;
    if (!active) {
      if (!m.el.paused) m.el.pause();
      continue;
    }
    if (running) {
      if (m.el.paused && !m.el.seeking && !m.el.ended) {
        if (Math.abs(m.el.currentTime - local) > SOFT_DRIFT) m.el.currentTime = local;
        m.el.playbackRate = rate;
        m.el.play().catch(() => {});
      }
      const drift = m.el.currentTime - local;
      if (Math.abs(drift) > HARD_DRIFT && !m.el.seeking && !m.el.ended) {
        m.el.currentTime = local;
      } else if (Math.abs(drift) > SOFT_DRIFT) {
        m.el.playbackRate = Math.max(0.5, rate * (1 - Math.max(-0.1, Math.min(0.1, drift))));
      } else if (m.el.playbackRate !== rate) {
        m.el.playbackRate = rate;
      }
    } else {
      // Paused, or holding for a slow track: everyone waits at the right position.
      if (!m.el.paused) m.el.pause();
      if (Math.abs(m.el.currentTime - local) > SOFT_DRIFT && !m.el.seeking) m.el.currentTime = local;
    }
    // Near its end a track has no "future data" to report, which is not starving. A track that errors, or keeps
    // the others waiting too long, is left to catch up on its own rather than freezing the whole playback.
    const nearEnd = m.el.ended || m.end - t < 0.5;
    const loading = playing && !nearEnd && !m.el.error && (m.el.readyState < 3 || m.el.seeking);
    if (!loading) m.waitingSince = 0;
    else if (!m.waitingSince) m.waitingSince = performance.now();
    if (loading && performance.now() - m.waitingSince < MAX_WAIT) starved = true;
  }
  // Hold the clock while anything that should be playing is still loading.
  if (playing && starved !== buffering) {
    setClock(t);
    buffering = starved;
  }
  // A participant tile shows its avatar while none of their cameras is on screen.
  for (const p of people.values()) {
    const showing = [...p.tile.querySelectorAll('video')].some((v) => !v.hidden);
    p.tile.querySelector('.avatar').hidden = showing;
  }
  layout(t);
  renderChat(t);
  if (!scrubbing) $('seek').value = total ? String(Math.round((t / total) * 1000)) : '0';
  $('time').textContent = fmt(t);
  $('banner').hidden = !(playing && buffering);
  $('banner').textContent = 'Loading…';
  requestAnimationFrame(loop);
}

// Reveal chat messages as playback reaches the moment they were sent.
function renderChat(t) {
  if (!chat.length) return;
  let n = 0;
  while (n < chat.length && chat[n].offset_ms <= t * 1000) n++;
  if (n === chatShown) return;
  const box = $('messages');
  if (n < chatShown || chatShown < 0) {
    box.replaceChildren();
    chatShown = 0;
  }
  for (let i = chatShown; i < n; i++) box.append(chatMessage(chat[i]));
  chatShown = n;
  if (!n) box.append(Object.assign(document.createElement('p'), { className: 'muted', textContent: 'Messages appear here as they were sent.' }));
  box.scrollTop = box.scrollHeight;
  if ($('chat').hidden && n) {
    $('btn-chat').innerHTML = `${icons.chat}<span class="dot"></span>`;
  }
}

function chatMessage(m) {
  const el = document.createElement('div');
  el.className = 'msg seekable';
  el.title = 'Jump to this moment';
  const who = document.createElement('div');
  who.className = 'who';
  who.textContent = `${m.name} · ${fmt(m.offset_ms / 1000)}`;
  const text = document.createElement('div');
  text.className = 'text';
  text.textContent = m.text;
  el.append(who, text);
  el.onclick = () => seek(m.offset_ms / 1000);
  return el;
}

function play() {
  if (clock() >= total) setClock(0);
  setClock(clock());
  playing = true;
  buffering = false;
  render();
}

function pause() {
  setClock(clock());
  playing = false;
  for (const m of media) m.el.pause();
  render();
}

function seek(t) {
  setClock(t);
  for (const m of media) {
    const local = t - m.start;
    if (local >= 0 && t < m.end) m.el.currentTime = local;
  }
}

function render() {
  $('play').innerHTML = playing ? icons.pause : icons.play;
  $('play').title = playing ? 'Pause (space)' : 'Play (space)';
}

$('play').onclick = () => (playing ? pause() : play());
$('btn-chat').innerHTML = icons.chat;
$('btn-chat').onclick = () => { $('chat').hidden = !$('chat').hidden; $('btn-chat').innerHTML = icons.chat; lastLayoutKey = ''; };
$('chat-close').onclick = () => { $('chat').hidden = true; lastLayoutKey = ''; };
$('seek').oninput = (e) => { scrubbing = true; $('time').textContent = fmt((e.target.value / 1000) * total); };
$('seek').onchange = (e) => { scrubbing = false; seek((e.target.value / 1000) * total); };
$('speed').onchange = (e) => { setClock(clock()); rate = Number(e.target.value); };
document.addEventListener('keydown', (e) => {
  if (e.target.closest('input, select') && e.key !== ' ') return;
  if (e.key === ' ') { e.preventDefault(); playing ? pause() : play(); }
  if (e.key === 'ArrowRight') seek(clock() + 10);
  if (e.key === 'ArrowLeft') seek(clock() - 10);
});
window.addEventListener('resize', () => { lastLayoutKey = ''; });

render();
load();
