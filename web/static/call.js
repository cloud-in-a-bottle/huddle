import {
  Room,
  RoomEvent,
  Track,
  VideoPresets,
  ScreenSharePresets,
  AudioPresets,
  DisconnectReason,
  createLocalVideoTrack,
  createLocalAudioTrack,
} from '/static/vendor/livekit-client.esm.mjs';
import { icons } from '/static/icons.js';

const $ = (id) => document.getElementById(id);
const secret = decodeURIComponent(location.pathname.split('/').filter(Boolean)[1] || '');
const wsURL = `${location.protocol === 'https:' ? 'wss' : 'ws'}://${location.host}`;

const store = {
  get(k, d) { try { const v = localStorage.getItem(`huddle.${k}`); return v === null ? d : JSON.parse(v); } catch { return d; } },
  set(k, v) { try { localStorage.setItem(`huddle.${k}`, JSON.stringify(v)); } catch { /* storage unavailable */ } },
};

// Media settings tuned for robustness: VP8 simulcast (the SFU forwards each viewer the layer their link can carry),
// adaptive stream (only download the resolution a tile is shown at), dynacast (stop encoding layers nobody watches),
// and Opus with RED (redundant audio) plus DTX.
const roomOptions = {
  adaptiveStream: true,
  dynacast: true,
  stopLocalTrackOnUnpublish: true,
  disconnectOnPageLeave: true,
  videoCaptureDefaults: { resolution: VideoPresets.h720.resolution },
  audioCaptureDefaults: { echoCancellation: true, noiseSuppression: true, autoGainControl: true },
  publishDefaults: {
    videoCodec: 'vp8',
    simulcast: true,
    videoEncoding: VideoPresets.h720.encoding,
    videoSimulcastLayers: [VideoPresets.h180, VideoPresets.h360],
    screenShareEncoding: ScreenSharePresets.h1080fps15.encoding,
    audioPreset: AudioPresets.music,
    dtx: true,
    red: true,
  },
};

let info = null;          // the room preview from the server
let room = null;
let micOn = store.get('micOn', true);
let camOn = store.get('camOn', true);
let devices = { audioinput: store.get('dev.audioinput', ''), videoinput: store.get('dev.videoinput', ''), audiooutput: store.get('dev.audiooutput', '') };
let previewVideo = null;  // LocalVideoTrack shown before joining
let previewAudio = null;  // LocalAudioTrack metered before joining
let meter = null;
let recording = false;
let leaving = false;

// ---------------- pre-join ----------------

function setCtl(btn, on, onIcon, offIcon) {
  btn.innerHTML = on ? onIcon : offIcon;
  btn.classList.toggle('off', !on);
}

function renderPrejoinControls() {
  setCtl($('pre-mic'), micOn, icons.mic, icons.micOff);
  setCtl($('pre-cam'), camOn, icons.cam, icons.camOff);
  $('preview-placeholder').hidden = !!(camOn && previewVideo);
}

function showError(msg) {
  const el = $('join-error');
  el.textContent = msg;
  el.hidden = !msg;
}

async function startPreviewVideo() {
  stopPreviewVideo();
  if (!camOn) return renderPrejoinControls();
  try {
    previewVideo = await createLocalVideoTrack({
      resolution: VideoPresets.h720.resolution,
      deviceId: devices.videoinput || undefined,
    });
    previewVideo.attach($('preview-video'));
  } catch (e) {
    console.warn('camera unavailable', e);
    camOn = false;
    showError(permissionMessage(e, 'camera'));
  }
  renderPrejoinControls();
}

function stopPreviewVideo() {
  if (previewVideo) { previewVideo.detach(); previewVideo.stop(); previewVideo = null; }
}

async function startPreviewAudio() {
  stopPreviewAudio();
  if (!micOn) return renderPrejoinControls();
  try {
    previewAudio = await createLocalAudioTrack({
      ...roomOptions.audioCaptureDefaults,
      deviceId: devices.audioinput || undefined,
    });
    startMeter(previewAudio.mediaStreamTrack);
  } catch (e) {
    console.warn('microphone unavailable', e);
    micOn = false;
    showError(permissionMessage(e, 'microphone'));
  }
  renderPrejoinControls();
}

function stopPreviewAudio() {
  stopMeter();
  if (previewAudio) { previewAudio.stop(); previewAudio = null; }
}

function startMeter(track) {
  stopMeter();
  const ctx = new AudioContext();
  const src = ctx.createMediaStreamSource(new MediaStream([track]));
  const analyser = ctx.createAnalyser();
  analyser.fftSize = 512;
  src.connect(analyser);
  const data = new Uint8Array(analyser.fftSize);
  let raf = 0;
  const tick = () => {
    analyser.getByteTimeDomainData(data);
    let peak = 0;
    for (const v of data) peak = Math.max(peak, Math.abs(v - 128));
    $('mic-meter').style.width = `${Math.min(100, (peak / 128) * 160)}%`;
    raf = requestAnimationFrame(tick);
  };
  tick();
  meter = { ctx, stop: () => cancelAnimationFrame(raf) };
}

function stopMeter() {
  if (meter) { meter.stop(); meter.ctx.close(); meter = null; }
  $('mic-meter').style.width = '0';
}

function permissionMessage(e, what) {
  if (e && (e.name === 'NotAllowedError' || e.name === 'SecurityError')) {
    return `Your browser blocked the ${what}. Allow it in the address bar to use it.`;
  }
  if (e && e.name === 'NotFoundError') return `No ${what} found.`;
  return `Could not start the ${what}${e && e.message ? `: ${e.message}` : ''}.`;
}

async function fillDeviceSelects(ids) {
  const kinds = [['audioinput', ids[0]], ['videoinput', ids[1]], ['audiooutput', ids[2]]];
  for (const [kind, id] of kinds) {
    const sel = $(id);
    let list = [];
    try { list = await Room.getLocalDevices(kind, false); } catch { /* no permission yet */ }
    sel.innerHTML = '';
    for (const d of list) {
      const opt = document.createElement('option');
      opt.value = d.deviceId;
      opt.textContent = d.label || `${kind} ${sel.length + 1}`;
      sel.append(opt);
    }
    const active = room ? room.getActiveDevice(kind) : devices[kind];
    if (active && list.some((d) => d.deviceId === active)) sel.value = active;
    const hide = kind === 'audiooutput' && (list.length === 0 || !('setSinkId' in HTMLMediaElement.prototype));
    sel.hidden = hide;
    const label = document.querySelector(`label[for=${id}]`);
    if (label) label.hidden = hide;
  }
}

async function initPrejoin() {
  $('name').value = store.get('name', '');
  renderPrejoinControls();

  let resp;
  try {
    resp = await fetch('/api/guest/join', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ secret }),
    });
  } catch {
    $('room-title').textContent = 'Cannot reach the server';
    return;
  }
  const body = await resp.json().catch(() => ({}));
  if (!resp.ok) {
    $('room-title').textContent = 'Link not valid';
    $('room-sub').textContent = body.error || 'Ask the host for a new link.';
    $('join-form').hidden = true;
    return;
  }
  info = body;
  document.title = `${info.room_name} · Huddle`;
  $('room-title').textContent = info.room_name;
  $('room-sub').textContent = info.is_host ? 'You are the host.' : 'Check your camera and microphone, then join.';
  $('rec-notice').hidden = !(info.recording || info.auto_record);
  $('join-btn').disabled = false;

  await Promise.all([startPreviewAudio(), startPreviewVideo()]);
  await fillDeviceSelects(['mic-select', 'cam-select', 'speaker-select']);
  navigator.mediaDevices?.addEventListener?.('devicechange', () => {
    fillDeviceSelects(room ? ['set-mic', 'set-cam', 'set-speaker'] : ['mic-select', 'cam-select', 'speaker-select']);
  });
  if (!$('name').value) $('name').focus();
}

$('pre-mic').onclick = async () => { micOn = !micOn; store.set('micOn', micOn); showError(''); await startPreviewAudio(); };
$('pre-cam').onclick = async () => { camOn = !camOn; store.set('camOn', camOn); showError(''); await startPreviewVideo(); };
$('mic-select').onchange = async (e) => { devices.audioinput = e.target.value; store.set('dev.audioinput', e.target.value); await startPreviewAudio(); };
$('cam-select').onchange = async (e) => { devices.videoinput = e.target.value; store.set('dev.videoinput', e.target.value); await startPreviewVideo(); };
$('speaker-select').onchange = (e) => { devices.audiooutput = e.target.value; store.set('dev.audiooutput', e.target.value); };

$('join-form').onsubmit = async (e) => {
  e.preventDefault();
  const name = $('name').value.trim();
  if (!name) return;
  store.set('name', name);
  $('join-btn').disabled = true;
  $('join-btn').textContent = 'Joining…';
  showError('');
  try {
    await join(name);
  } catch (err) {
    console.error(err);
    showError(`Could not join: ${err.message || err}`);
    $('join-btn').disabled = false;
    $('join-btn').textContent = 'Join';
    if (room) { await room.disconnect(); room = null; }
  }
};

// ---------------- call ----------------

async function join(name) {
  const resp = await fetch('/api/guest/join', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ secret, name }),
  });
  const body = await resp.json().catch(() => ({}));
  if (!resp.ok) throw new Error(body.error || `server returned ${resp.status}`);
  info = body;

  room = new Room({
    ...roomOptions,
    audioOutput: devices.audiooutput ? { deviceId: devices.audiooutput } : undefined,
  });
  wireRoomEvents(room);
  await room.connect(wsURL, info.token);

  // Publish the preview tracks rather than reopening the devices: joining is instant and keeps the same camera.
  stopMeter();
  const pubs = [];
  if (previewAudio && micOn) pubs.push(room.localParticipant.publishTrack(previewAudio));
  else stopPreviewAudio();
  if (previewVideo && camOn) {
    previewVideo.detach();
    pubs.push(room.localParticipant.publishTrack(previewVideo));
  } else stopPreviewVideo();
  await Promise.all(pubs);
  previewAudio = null;
  previewVideo = null;

  $('prejoin').hidden = true;
  $('call').hidden = false;
  $('call-title').textContent = info.room_name;
  $('btn-rec').hidden = !info.is_host;
  readRecordingFlag();
  render();
  if (!room.canPlaybackAudio) $('btn-audio').hidden = false;
  loadChatHistory();
}

function wireRoomEvents(r) {
  const rerender = () => render();
  r.on(RoomEvent.ParticipantConnected, rerender)
    .on(RoomEvent.ParticipantDisconnected, rerender)
    .on(RoomEvent.TrackSubscribed, (track) => { if (track.kind === Track.Kind.Audio) attachAudio(track); render(); })
    .on(RoomEvent.TrackUnsubscribed, (track) => { if (track.kind === Track.Kind.Audio) track.detach().forEach((el) => el.remove()); render(); })
    .on(RoomEvent.TrackMuted, rerender)
    .on(RoomEvent.TrackUnmuted, rerender)
    .on(RoomEvent.TrackPublished, rerender)
    .on(RoomEvent.TrackUnpublished, rerender)
    .on(RoomEvent.LocalTrackPublished, rerender)
    .on(RoomEvent.LocalTrackUnpublished, rerender)
    .on(RoomEvent.ActiveSpeakersChanged, rerender)
    .on(RoomEvent.ConnectionQualityChanged, rerender)
    .on(RoomEvent.ParticipantNameChanged, rerender)
    .on(RoomEvent.RoomMetadataChanged, () => { readRecordingFlag(); })
    .on(RoomEvent.Reconnecting, () => banner('Connection lost, reconnecting…'))
    .on(RoomEvent.Reconnected, () => banner(''))
    .on(RoomEvent.SignalReconnecting, () => banner('Reconnecting…'))
    .on(RoomEvent.MediaDevicesError, (e) => banner(permissionMessage(e, 'device'), 6000))
    .on(RoomEvent.AudioPlaybackStatusChanged, () => { $('btn-audio').hidden = r.canPlaybackAudio; })
    .on(RoomEvent.Disconnected, (reason) => onDisconnected(reason));
  r.on(RoomEvent.DataReceived, (payload, _participant, _kind, topic) => {
    if (topic !== 'huddle.chat') return;
    try { addMessage(JSON.parse(new TextDecoder().decode(payload))); } catch { /* malformed */ }
  });
  // Messages sent while the connection was down are in the history.
  r.on(RoomEvent.Reconnected, () => loadChatHistory());
}

function attachAudio(track) {
  const el = track.attach();
  el.hidden = true;
  document.body.append(el);
}

let bannerTimer = 0;
function banner(text, ms) {
  clearTimeout(bannerTimer);
  $('banner').textContent = text;
  $('banner').hidden = !text;
  if (text && ms) bannerTimer = setTimeout(() => { $('banner').hidden = true; }, ms);
}

function readRecordingFlag() {
  let md = {};
  try { md = JSON.parse(room.metadata || '{}'); } catch { /* not ours */ }
  recording = !!md.recording;
  $('rec-badge').hidden = !recording;
  renderControls();
}

function onDisconnected(reason) {
  document.querySelectorAll('audio').forEach((el) => el.remove());
  $('call').hidden = true;
  $('settings').hidden = true;
  $('ended').hidden = false;
  if (leaving || reason === DisconnectReason.CLIENT_INITIATED) {
    $('ended-title').textContent = 'You left the call';
  } else if (reason === DisconnectReason.ROOM_DELETED) {
    $('ended-title').textContent = 'The host closed this room';
    $('rejoin').hidden = true;
  } else if (reason === DisconnectReason.PARTICIPANT_REMOVED) {
    $('ended-title').textContent = 'You were removed from the call';
  } else if (reason === DisconnectReason.DUPLICATE_IDENTITY) {
    $('ended-title').textContent = 'You joined from another tab';
  } else {
    $('ended-title').textContent = 'Disconnected';
    $('ended-sub').textContent = 'The connection to the call was lost.';
  }
}

// ---- tiles ----

const tiles = new Map(); // key -> element

function tileFor(key, participant, source) {
  let el = tiles.get(key);
  if (!el) {
    el = document.createElement('div');
    el.className = 'tile';
    el.innerHTML = `
      <video autoplay playsinline muted></video>
      <div class="avatar"><span></span></div>
      <div class="label"><span class="muted-icon"></span><span class="name"></span><span class="quality"><i></i><i></i><i></i></span></div>`;
    el.classList.toggle('local', participant.isLocal);
    el.classList.toggle('camera', source === Track.Source.Camera);
    el.classList.toggle('screen', source === Track.Source.ScreenShare);
    tiles.set(key, el);
  }
  return el;
}

function updateTile(el, participant, source) {
  const pub = participant.getTrackPublication(source);
  const track = pub && !pub.isMuted ? pub.track : null;
  const video = el.querySelector('video');
  if (el._track !== track) {
    if (el._track) el._track.detach(video);
    if (track) track.attach(video);
    el._track = track;
  }
  video.hidden = !track;
  el.querySelector('.avatar').hidden = !!track;
  const name = participant.name || participant.identity;
  el.querySelector('.avatar span').textContent = initials(name);
  const isScreen = source === Track.Source.ScreenShare;
  el.querySelector('.name').textContent = `${name}${participant.isLocal ? ' (you)' : ''}${isScreen ? ' · screen' : ''}`;
  const micPub = participant.getTrackPublication(Track.Source.Microphone);
  el.querySelector('.muted-icon').innerHTML = !isScreen && (!micPub || micPub.isMuted) ? icons.micOff : '';
  el.classList.toggle('speaking', !isScreen && participant.isSpeaking);
  const q = el.querySelector('.quality');
  q.className = `quality ${participant.connectionQuality || ''}`;
  q.title = `Connection: ${participant.connectionQuality || 'unknown'}`;
  q.hidden = isScreen;
}

function initials(name) {
  const parts = name.trim().split(/\s+/).filter(Boolean);
  return ((parts[0]?.[0] || '?') + (parts.length > 1 ? parts[parts.length - 1][0] : '')).toUpperCase();
}

function render() {
  if (!room) return;
  const participants = [room.localParticipant, ...room.remoteParticipants.values()];
  const wanted = [];
  const screens = [];
  for (const p of participants) {
    wanted.push([`${p.identity}|camera`, p, Track.Source.Camera]);
    const sp = p.getTrackPublication(Track.Source.ScreenShare);
    if (sp && (p.isLocal || sp.track || sp.isSubscribed)) screens.push([`${p.identity}|screen`, p, Track.Source.ScreenShare]);
  }
  const keep = new Set([...wanted, ...screens].map(([k]) => k));
  for (const [key, el] of tiles) {
    if (!keep.has(key)) {
      if (el._track) el._track.detach(el.querySelector('video'));
      el.remove();
      tiles.delete(key);
    }
  }

  // A screen share takes the stage; everyone else (and any further shares) go to the strip.
  const focused = screens.length ? screens[screens.length - 1] : null;
  const strip = [...screens.filter((s) => s !== focused), ...wanted];
  const focus = $('focus');
  const grid = $('grid');
  $('stage').classList.toggle('has-focus', !!focused);
  if (focused) {
    const el = tileFor(...focused);
    updateTile(el, focused[1], focused[2]);
    if (el.parentNode !== focus) focus.replaceChildren(el);
  } else {
    focus.replaceChildren();
  }
  strip.forEach(([key, p, source], i) => {
    const el = tileFor(key, p, source);
    updateTile(el, p, source);
    if (grid.children[i] !== el) grid.insertBefore(el, grid.children[i] || null);
  });
  while (grid.children.length > strip.length) grid.lastChild.remove();

  const n = strip.length;
  const wide = grid.clientWidth > grid.clientHeight * 1.2;
  let cols = Math.ceil(Math.sqrt(n));
  if (!wide && n > 1) cols = Math.max(1, Math.floor(Math.sqrt(n)));
  grid.style.setProperty('--cols', focused ? 1 : String(cols));
  $('participant-count').textContent = `${participants.length} in call`;
  renderControls();
}

window.addEventListener('resize', () => render());

function renderControls() {
  if (!room) return;
  const lp = room.localParticipant;
  setCtl($('btn-mic'), lp.isMicrophoneEnabled, icons.mic, icons.micOff);
  setCtl($('btn-cam'), lp.isCameraEnabled, icons.cam, icons.camOff);
  $('btn-screen').innerHTML = icons.screen;
  $('btn-screen').classList.toggle('on', lp.isScreenShareEnabled);
  $('btn-chat').innerHTML = icons.chat + ($('btn-chat')._unread ? '<span class="dot"></span>' : '');
  $('btn-settings').innerHTML = icons.settings;
  $('btn-rec').innerHTML = icons.rec;
  $('btn-rec').classList.toggle('off', recording);
  $('btn-rec').title = recording ? 'Stop recording' : 'Start recording';
  $('btn-leave').innerHTML = icons.leave;
}

async function toggleMic() {
  const lp = room.localParticipant;
  await lp.setMicrophoneEnabled(!lp.isMicrophoneEnabled, { ...roomOptions.audioCaptureDefaults, deviceId: devices.audioinput || undefined });
  store.set('micOn', lp.isMicrophoneEnabled);
  renderControls();
}

async function toggleCam() {
  const lp = room.localParticipant;
  await lp.setCameraEnabled(!lp.isCameraEnabled, { resolution: VideoPresets.h720.resolution, deviceId: devices.videoinput || undefined });
  store.set('camOn', lp.isCameraEnabled);
  render();
}

$('btn-mic').onclick = () => toggleMic().catch((e) => banner(permissionMessage(e, 'microphone'), 6000));
$('btn-cam').onclick = () => toggleCam().catch((e) => banner(permissionMessage(e, 'camera'), 6000));
$('btn-screen').onclick = async () => {
  const lp = room.localParticipant;
  try {
    await lp.setScreenShareEnabled(!lp.isScreenShareEnabled, { audio: true, contentHint: 'detail', resolution: ScreenSharePresets.h1080fps15.resolution });
  } catch (e) {
    if (e?.name !== 'NotAllowedError') banner(`Screen share failed: ${e.message || e}`, 6000);
  }
  render();
};
$('btn-leave').onclick = async () => { leaving = true; await room.disconnect(); };
$('btn-audio').onclick = async () => { await room.startAudio(); $('btn-audio').hidden = true; };
$('rejoin').onclick = () => location.reload();

$('btn-rec').onclick = async () => {
  $('btn-rec').disabled = true;
  try {
    const resp = await fetch(`/api/rooms/${encodeURIComponent(info.room_id)}/recording`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ on: !recording }),
    });
    if (!resp.ok) throw new Error((await resp.json().catch(() => ({}))).error || resp.status);
  } catch (e) {
    banner(`Recording: ${e.message || e}`, 6000);
  } finally {
    $('btn-rec').disabled = false;
  }
};

// ---- chat ----

$('btn-chat').onclick = () => {
  const chat = $('chat');
  chat.hidden = !chat.hidden;
  $('btn-chat')._unread = false;
  renderControls();
  if (!chat.hidden) $('chat-input').focus();
  render();
};
$('chat-close').onclick = () => { $('chat').hidden = true; render(); };
$('chat-form').onsubmit = async (e) => {
  e.preventDefault();
  const text = $('chat-input').value.trim();
  if (!text) return;
  $('chat-input').value = '';
  try {
    const resp = await chatFetch('POST', { text });
    addMessage(resp);
  } catch (err) {
    $('chat-input').value = text;
    banner(`Message not sent: ${err.message || err}`, 5000);
  }
};

// Chat goes through the server, which keeps the call's history (for late joiners) and relays each message to the
// room as a data packet. Messages are deduplicated by id, since your own comes back both ways.
const seenMessages = new Set();

async function chatFetch(method, body) {
  const resp = await fetch('/api/guest/chat', {
    method,
    headers: { 'X-Huddle-Chat-Token': info.chat_token, ...(body ? { 'Content-Type': 'application/json' } : {}) },
    body: body ? JSON.stringify(body) : undefined,
  });
  const data = await resp.json().catch(() => ({}));
  if (!resp.ok) throw new Error(data.error || resp.status);
  return data;
}

async function loadChatHistory() {
  try {
    const msgs = await chatFetch('GET');
    for (const m of msgs) addMessage(m);
  } catch (err) {
    console.warn('chat history unavailable', err);
  }
}

function addMessage(m) {
  if (!m || !m.id || seenMessages.has(m.id)) return;
  seenMessages.add(m.id);
  const mine = m.identity === info.identity;
  const sent = new Date(m.sent_at);
  const el = document.createElement('div');
  el.className = 'msg';
  el.dataset.sentAt = String(sent.getTime());
  const whoEl = document.createElement('div');
  whoEl.className = 'who';
  whoEl.textContent = `${mine ? 'You' : m.name} · ${sent.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })}`;
  const textEl = document.createElement('div');
  textEl.className = 'text';
  textEl.textContent = m.text;
  el.append(whoEl, textEl);
  // History can arrive after live messages; keep the list in send order.
  const box = $('messages');
  const after = [...box.children].find((c) => Number(c.dataset.sentAt) > sent.getTime());
  box.insertBefore(el, after || null);
  if (!after) box.scrollTop = box.scrollHeight;
  if ($('chat').hidden && !mine) {
    $('btn-chat')._unread = true;
    renderControls();
  }
}

// ---- settings ----

$('btn-settings').onclick = async () => {
  await fillDeviceSelects(['set-mic', 'set-cam', 'set-speaker']);
  $('settings').hidden = false;
};
$('settings-done').onclick = () => { $('settings').hidden = true; };
$('settings').onclick = (e) => { if (e.target === $('settings')) $('settings').hidden = true; };
for (const [id, kind] of [['set-mic', 'audioinput'], ['set-cam', 'videoinput'], ['set-speaker', 'audiooutput']]) {
  $(id).onchange = async (e) => {
    devices[kind] = e.target.value;
    store.set(`dev.${kind}`, e.target.value);
    try { await room.switchActiveDevice(kind, e.target.value); } catch (err) { banner(`Could not switch device: ${err.message || err}`, 5000); }
  };
}

// ---- keyboard ----

document.addEventListener('keydown', (e) => {
  if (!room || $('call').hidden || e.target.closest('input, select, textarea') || e.metaKey || e.ctrlKey || e.altKey) return;
  if (e.key === 'm') toggleMic().catch(() => {});
  if (e.key === 'v') toggleCam().catch(() => {});
});

initPrejoin();
