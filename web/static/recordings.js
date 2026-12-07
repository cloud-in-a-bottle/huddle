import { $, h, api, fmtDuration, guardedWith, copyButton, linkInput, poll } from '/static/common.js';

const guarded = guardedWith(refresh);

function renderRecordings(recs) {
  const box = $('recordings');
  box.replaceChildren();
  if (!recs.length) {
    box.append(h('p', { class: 'empty' }, 'No recordings yet. Start one from a room, or turn on "Record automatically".'));
    return;
  }
  for (const rec of recs) {
    const started = new Date(rec.started_at);
    const ended = rec.ended_at ? new Date(rec.ended_at) : null;
    const status = rec.active ? h('span', { class: 'rec-badge' }, 'REC') : h('span', { class: 'pill' }, ended ? fmtDuration(ended - started) : '');
    const shareLink = rec.share_secret ? linkInput(`${location.origin}/r/${rec.share_secret}`, 'Share link') : null;
    box.append(h('div', { class: 'card' },
      h('div', { class: 'row' },
        h('span', { class: 'room-name grow' }, rec.room_name, h('span', { class: 'muted' }, ` · ${started.toLocaleString()}`)),
        status,
        ended ? h('a', { class: 'btn small primary', href: `/recordings/${rec.id}`, target: '_blank', rel: 'noopener' }, 'Watch') : null,
        ended && !rec.share_secret ? h('button', { class: 'btn small', type: 'button', onclick: guarded(() => api('POST', `/api/recordings/${rec.id}/share`)) }, 'Share') : null,
        rec.active ? null : h('button', { class: 'btn small', type: 'button', onclick: guarded(async () => {
          if (confirm(`Delete this recording of "${rec.room_name}"? This can't be undone.`)) await api('DELETE', `/api/recordings/${rec.id}`);
        }) }, 'Delete'),
      ),
      shareLink ? h('div', { class: 'share-box' },
        shareLink,
        copyButton(shareLink),
        h('button', { class: 'btn small', type: 'button', onclick: guarded(async () => {
          if (confirm('Stop sharing? The link stops working for everyone who has it.')) await api('DELETE', `/api/recordings/${rec.id}/share`);
        }) }, 'Stop sharing'),
      ) : null,
    ));
  }
}

let refreshing = false;
async function refresh() {
  if (refreshing) return;
  refreshing = true;
  try {
    renderRecordings(await api('GET', '/api/recordings'));
  } catch (err) {
    console.error(err);
  } finally {
    refreshing = false;
  }
}

// Keep in-progress recordings fresh.
poll(refresh, '#recordings');
