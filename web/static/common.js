// Helpers shared by the owner pages.
import { icons } from '/static/icons.js';

export const $ = (id) => document.getElementById(id);

export function h(tag, attrs = {}, ...children) {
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

export async function api(method, path, body) {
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

export function fmtDuration(ms) {
  const s = Math.round(ms / 1000);
  const m = Math.floor(s / 60);
  return m >= 60 ? `${Math.floor(m / 60)}h ${m % 60}m` : `${m}m ${String(s % 60).padStart(2, '0')}s`;
}

// guardedWith(refresh) wraps a click handler: disables the button while it runs, alerts on error, then refreshes.
export function guardedWith(refresh) {
  return (fn) => async (e) => {
    const btn = e?.currentTarget;
    if (btn) btn.disabled = true;
    try { await fn(e); } catch (err) { alert(err.message || err); } finally { if (btn) btn.disabled = false; }
    await refresh();
  };
}

export function copyButton(input, label = 'Copy', cls = 'btn small') {
  const content = `${icons.copy} ${label}`;
  const btn = h('button', { class: cls, type: 'button', html: content, onclick: async () => {
    try { await navigator.clipboard.writeText(input.value); btn.textContent = 'Copied'; } catch { input.select(); }
    setTimeout(() => { btn.innerHTML = content; }, 1500);
  } });
  return btn;
}

export function linkInput(value, label) {
  return h('input', { type: 'text', value, readonly: true, 'aria-label': label, onfocus: (e) => e.target.select() });
}

// Polls fn every few seconds, but not while the owner is interacting with a field inside `within`.
export function poll(fn, within) {
  fn();
  setInterval(() => { if (!document.activeElement?.closest(`${within} input`)) fn(); }, 5000);
}
