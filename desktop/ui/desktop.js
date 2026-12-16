// The remote desktop view: noVNC, fed through the app instead of a WebSocket.
import RFB from './novnc/core/rfb.js';

const { invoke, Channel } = window.__TAURI__.core;
const $ = (id) => document.getElementById(id);

/** Looks enough like a WebSocket for noVNC. */
class Bridge {
  binaryType = 'arraybuffer';
  protocol = '';
  readyState = 'connecting';
  onopen = null;
  onmessage = null;
  onerror = null;
  onclose = null;

  // noVNC reuses its buffer, so send a copy.
  send(data) {
    if (this.readyState === 'open') invoke('desktop_send', new Uint8Array(data).slice()).catch(() => this.close());
  }

  close() {
    if (this.readyState === 'closed') return;
    this.readyState = 'closed';
    invoke('desktop_close');
    this.onclose?.({ code: 1000, reason: '', wasClean: true });
  }
}

let rfb = null;

function end() {
  if (!rfb) return;
  const old = rfb;
  rfb = null;
  $('desktop').hidden = true;
  $('screen').replaceChildren();
  try { old.disconnect(); } catch { /* already gone */ }
}

/**
 * Shows the host's screen. `askPassword` returns the VNC password or null, and
 * `closed` is told why the view ended.
 */
async function open(title, askPassword, closed) {
  end();
  const bridge = new Bridge();
  const incoming = new Channel();
  const early = [];
  let ready = false;
  const receive = (data) => {
    if (!data.byteLength) bridge.close();
    else bridge.onmessage?.({ data });
  };
  incoming.onmessage = (data) => (ready ? receive(data) : early.push(data));
  await invoke('desktop_open', { onData: incoming });

  $('desktop-title').textContent = title;
  $('desktop').hidden = false;
  const view = new RFB($('screen'), bridge, { shared: true });
  rfb = view;
  view.scaleViewport = true;
  view.addEventListener('credentialsrequired', async () => {
    const password = await askPassword();
    if (password === null) end();
    else view.sendCredentials({ password });
  });
  let failure = '';
  view.addEventListener('securityfailure', (e) => { failure = e.detail.reason || 'wrong password'; });
  view.addEventListener('disconnect', (e) => {
    const ours = rfb !== view;
    if (!ours) end();
    bridge.close();
    closed(ours ? '' : failure || (e.detail.clean ? 'closed by the host' : 'the connection was lost'));
  });
  if (bridge.readyState === 'connecting') {
    bridge.readyState = 'open';
    bridge.onopen?.();
  }
  ready = true;
  early.splice(0).forEach(receive);
  view.focus();
}

$('desktop-close').onclick = end;
window.remoteDesktop = { open, close: end };
