import { $, h, api, guardedWith, copyButton, linkInput, poll } from '/static/common.js';

const guarded = guardedWith(refresh);

function renderRooms(rooms) {
  const box = $('rooms');
  box.replaceChildren();
  if (!rooms.length) {
    box.append(h('p', { class: 'empty' }, 'No rooms yet.'));
    return;
  }
  for (const room of rooms) {
    const link = linkInput(`${location.origin}/j/${room.secret}`, 'Join link');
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
      h('div', { class: 'link-box' }, link, copyButton(link, 'Copy link', 'btn'), h('a', { class: 'btn primary', href: `/j/${room.secret}`, target: '_blank', rel: 'noopener' }, 'Join')),
      h('div', { class: 'row' },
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

let refreshing = false;
async function refresh() {
  if (refreshing) return;
  refreshing = true;
  try {
    renderRooms(await api('GET', '/api/rooms'));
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

// Keep participant counts and recording state fresh.
poll(refresh, '#rooms');
