'use strict';

const { invoke } = window.__TAURI__.core;
const { listen } = window.__TAURI__.event;
const $ = (id) => document.getElementById(id);

const state = {
  link: 'off', // off | connecting | on
  hosts: [],
  editorApp: '',
  defaultSignal: '',
  storePath: '',
  chosen: null, // key of the host highlighted in the sidebar
  active: null, // key of the host we are connected or connecting to
  host: '', // identity of the connected machine
  cwd: '/',
  entries: [],
  selected: null,
  editor: null, // { host, path, stamp, saved, crlf }
  attempt: 0, // bumped to abandon pending reconnects
  passwords: new Map(), // kept only while the app runs, to reconnect
};

/* ---------- helpers ---------- */

const join = (dir, name) => (dir.endsWith('/') ? dir : dir + '/') + name;
const parentOf = (p) => p.slice(0, p.lastIndexOf('/')) || '/';

function normalize(input) {
  const parts = [];
  for (const s of input.trim().split('/')) {
    if (s === '..') parts.pop();
    else if (s && s !== '.') parts.push(s);
  }
  return '/' + parts.join('/');
}

function humanSize(n) {
  const units = ['B', 'KB', 'MB', 'GB', 'TB'];
  let i = 0;
  while (n >= 1024 && i < units.length - 1) { n /= 1024; i++; }
  return i ? `${n.toFixed(1)} ${units[i]}` : `${n} B`;
}

function formatTime(secs) {
  if (!secs) return '';
  const d = new Date(secs * 1000);
  const p = (v) => String(v).padStart(2, '0');
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}`;
}

// File names come from the host, so they are only ever inserted as text.
function el(tag, text, props = {}) {
  const node = Object.assign(document.createElement(tag), props);
  if (text != null) node.textContent = text;
  return node;
}

const message = (e) => (typeof e === 'string' ? e : e?.message ?? String(e));

function log(line) {
  const box = $('log');
  box.textContent = (box.textContent + line + '\n').slice(-40000);
  box.scrollTop = box.scrollHeight;
}

function status(text, isError = false) {
  $('status').textContent = text;
  $('status').className = isError ? 'error' : '';
  if (isError) log('error: ' + text);
  $('progress').hidden = true;
}

const fail = (e) => status(message(e), true);

/* ---------- dialogs ---------- */

let dialogQueue = Promise.resolve();

/** Shows one dialog at a time. Resolves true when confirmed. */
function ask({ title, body = [], ok = 'OK', cancel = 'Cancel', danger = false }) {
  const show = () => new Promise((resolve) => {
    const dialog = $('dialog');
    $('dialog-title').textContent = title;
    $('dialog-body').replaceChildren(...body.map((b) => (typeof b === 'string' ? el('p', b) : b)));
    $('dialog-ok').textContent = ok ?? '';
    $('dialog-ok').hidden = ok === null;
    $('dialog-ok').className = danger ? 'danger' : 'primary';
    $('dialog-cancel').textContent = cancel;
    dialog.returnValue = 'cancel';
    dialog.addEventListener('close', () => resolve(dialog.returnValue === 'ok'), { once: true });
    dialog.showModal();
    (dialog.querySelector('input') ?? $('dialog-cancel')).focus();
  });
  const result = dialogQueue.then(show);
  dialogQueue = result;
  return result;
}

// Enter in a field confirms, rather than pressing the first (Cancel) button.
$('dialog-body').addEventListener('keydown', (e) => {
  if (e.key === 'Enter' && e.target.tagName === 'INPUT') {
    e.preventDefault();
    $('dialog-ok').click();
  }
});

function field(label, value, type = 'text') {
  const input = el('input', null, { type, value, spellcheck: false, autocapitalize: 'off' });
  const wrap = el('label', label);
  wrap.append(input);
  return { wrap, input };
}

async function askName(title, initial, ok) {
  const f = field('Name', initial);
  if (!(await ask({ title, body: [f.wrap], ok }))) return null;
  const name = f.input.value.trim();
  if (!name || name === '.' || name === '..' || name.includes('/')) {
    status('A name cannot be empty or contain "/".', true);
    return null;
  }
  return name;
}

async function openSettings() {
  const editor = field('External editor (empty = system default)', state.editorApp);
  const body = [editor.wrap, `Hosts are saved to ${state.storePath}`];
  if (!(await ask({ title: 'Settings', body, ok: 'Save' }))) return;
  try {
    applyList(await invoke('set_editor', { editor: editor.input.value }));
    status('Settings saved.');
  } catch (e) { fail(e); }
}

/* ---------- hosts ---------- */

const findHost = (key) => state.hosts.find((h) => h.key === key);

function applyList(list) {
  state.hosts = list.hosts;
  state.editorApp = list.editor;
  state.storePath = list.path;
  state.defaultSignal = list.default_signal;
  if (!findHost(state.chosen)) state.chosen = state.hosts[0]?.key ?? null;
  render();
}

function renderHosts() {
  const items = state.hosts.map((h) => {
    const online = state.link === 'on' && h.key === state.active;
    const item = el('li', h.name, {
      title: `${h.id}\n${h.signal}`,
      className: [h.key === state.chosen ? 'selected' : '', online ? 'online' : ''].join(' '),
      tabIndex: 0,
    });
    // Update classes in place so that a double click still reaches the item.
    const choose = () => {
      state.chosen = h.key;
      for (const other of $('hosts').children) other.classList.toggle('selected', other === item);
    };
    item.onclick = choose;
    item.ondblclick = () => switchTo(h.key);
    item.onkeydown = (e) => { if (e.key === 'Enter') switchTo(h.key); };
    item.oncontextmenu = (e) => {
      e.preventDefault();
      e.stopPropagation();
      choose();
      // The keyboard's menu key gives no position: open next to the host.
      const box = item.getBoundingClientRect();
      showMenu(e.clientX || box.left + 16, e.clientY || box.bottom, hostActions(h.key));
    };
    return item;
  });
  if (!items.length) items.push(el('li', 'No hosts yet. Add one to begin.', { className: 'hint' }));
  $('hosts').replaceChildren(...items);
}

const toggleLog = () => { $('log').hidden = !$('log').hidden; };
const logAction = () => [$('log').hidden ? 'Show log' : 'Hide log', toggleLog];

/** The right-click menu of a host. */
function hostActions(key) {
  const current = state.link !== 'off' && state.active === key;
  return [
    current
      ? [state.link === 'on' ? 'Disconnect' : 'Cancel connecting', disconnect]
      : ['Connect', () => switchTo(key)],
    ['Remote desktop', () => remoteDesktop(key)],
    ['Edit host', () => findHost(key) && hostForm(findHost(key))],
    ['Remove', () => { state.chosen = key; removeHost(); }, 'danger'],
    logAction(),
  ];
}

/** Opens the screen of a host, connecting to it first if needed. */
async function remoteDesktop(key) {
  if (state.link !== 'on' || state.active !== key) {
    await switchTo(key);
    if (state.link !== 'on' || state.active !== key) return;
  }
  const name = findHost(key).name;
  status('Opening the remote desktop…');
  try {
    await window.remoteDesktop.open(`${name}: remote desktop`, async () => {
      const input = field('VNC password', '', 'password');
      const ok = await ask({ title: `VNC password for ${name}`, body: [input.wrap], ok: 'Continue' });
      return ok ? input.input.value : null;
    }, (why) => status(why ? `Remote desktop ended: ${why}` : 'Remote desktop closed.', !!why));
    status('Remote desktop open.');
  } catch (e) {
    fail(e);
  }
}

function hideMenu() { $('menu').hidden = true; }

function showMenu(x, y, actions) {
  const menu = $('menu');
  menu.replaceChildren(...actions.map(([label, run, className = '']) => {
    const button = el('button', label, { type: 'button', className, role: 'menuitem' });
    button.onclick = () => { hideMenu(); run(); };
    return button;
  }));
  menu.hidden = false;
  // Keep it inside the window.
  menu.style.left = `${Math.min(x, window.innerWidth - menu.offsetWidth - 4)}px`;
  menu.style.top = `${Math.min(y, window.innerHeight - menu.offsetHeight - 4)}px`;
  menu.firstElementChild.focus();
}

async function switchTo(key) {
  if (state.link !== 'off' && state.active === key) return;
  if (state.editor && !(await closeEditor())) return;
  state.passwords.delete(key); // ask again, in case it changed
  await connect(key);
}

/** Settings of a saved host. */
async function hostForm(host) {
  const name = field('Name', host.name);
  const signal = field('Signaling server', host.signal || state.defaultSignal);
  const needs = el('input', null, { type: 'checkbox', checked: !!host.password_required });
  const password = el('label', null, { className: 'check' });
  password.append(needs, 'Ask for a password when connecting');
  if (!(await ask({ title: 'Edit host', body: [name.wrap, signal.wrap, password], ok: 'Save' }))) return;
  try {
    const [key, list] = await invoke('save_host', { host: {
      ...host, name: name.input.value, signal: signal.input.value, password_required: needs.checked,
    } });
    state.chosen = key;
    applyList(list);
    const reconnectNeeded = state.link === 'on' && state.active === key;
    status('Host saved.' + (reconnectNeeded ? ' Reconnect to apply the changes.' : ''));
  } catch (e) {
    fail(e);
  }
}

/** Shows a changing code until the owner of the host accepts this device. */
async function addHost() {
  const signal = field('Signaling server (the same one the host uses)', state.defaultSignal);
  if (!(await ask({ title: 'Add host', body: [signal.wrap], ok: 'Show code' }))) return;

  const code = el('p', '…', { id: 'pair-code' });
  const left = el('p', '', { id: 'pair-left', className: 'muted' });
  const copy = el('button', 'Copy', { type: 'button', id: 'pair-copy', disabled: true });
  copy.onclick = async () => {
    try {
      await navigator.clipboard.writeText(code.textContent);
      copy.textContent = 'Copied';
    } catch {
      copy.textContent = 'Could not copy; select the text';
    }
  };
  let until = 0;
  const timer = setInterval(() => {
    if (until) left.textContent = `New code in ${Math.max(0, Math.round((until - Date.now()) / 1000))}s`;
  }, 500);
  const stop = await listen('pair-code', ({ payload: [text, seconds] }) => {
    code.textContent = `wftp add ${text}`;
    copy.disabled = false;
    copy.textContent = 'Copy'; // what was copied before has expired
    until = Date.now() + seconds * 1000;
  });
  const closed = ask({
    title: 'Add this device',
    body: ['On the computer you want to reach, run:', code, copy, left],
    ok: null,
  });
  let done = false;
  let host = null;
  let failure = null;
  invoke('add_device', { signal: signal.input.value })
    .then((h) => { host = h; })
    .catch((e) => { failure = e; })
    .finally(() => {
      done = true;
      if (code.isConnected && $('dialog').open) $('dialog').close('ok');
    });
  await closed;
  clearInterval(timer);
  stop();
  if (!done) return invoke('cancel_add');
  if (failure) return fail(failure);
  if (!host) return;
  try {
    const [key, list] = await invoke('save_host', { host: { ...host, key: '' } });
    state.chosen = key;
    applyList(list);
    status(`Added ${host.name}. Click Connect.`);
  } catch (e) { fail(e); }
}

async function removeHost() {
  const host = findHost(state.chosen);
  if (!host) return;
  const body = [`Remove "${host.name}" from this app? Nothing on that machine is changed.`];
  if (!(await ask({ title: 'Remove host', body, ok: 'Remove', danger: true }))) return;
  if (state.active === host.key) {
    if (state.editor && !(await closeEditor())) return;
    if (state.link !== 'off') await disconnect();
    state.active = null;
  }
  try {
    applyList(await invoke('remove_host', { key: host.key }));
    status(`Removed ${host.name}.`);
  } catch (e) { fail(e); }
}

/* ---------- rendering ---------- */

const selectedEntry = () => state.entries.find((e) => e.name === state.selected);

function render() {
  const on = state.link === 'on';
  const editing = !!state.editor;
  hideMenu();
  renderHosts();
  $('nav').hidden = $('actions').hidden = !on || editing;
  $('editor').hidden = !editing;
  $('browser').hidden = !on || editing;
  $('empty').hidden = on || editing;
  $('empty').textContent = state.link === 'connecting'
    ? 'Connecting to host over WebRTC…'
    : 'Not connected. Double-click a host to connect, or right-click it for more.';
  $('back').disabled = state.cwd === '/';
  renderActions();
}

function renderActions() {
  const entry = selectedEntry();
  for (const button of document.querySelectorAll('[data-sel]')) button.disabled = !entry;
  const edit = $('edit'); // an icon, so only its name changes
  edit.title = entry?.is_dir ? 'Open' : 'Edit';
  edit.setAttribute('aria-label', edit.title);
  if (entry?.is_dir) $('preview').disabled = $('quick').disabled = $('download').disabled = true;
}

function renderRows() {
  const query = $('search').value.trim().toLowerCase();
  // Names starting with "." are hidden unless asked for.
  const visible = $('show-hidden').checked ? state.entries : state.entries.filter((e) => !e.name.startsWith('.'));
  const shown = visible.filter((e) => e.name.toLowerCase().includes(query));
  // Never leave an action pointed at a file that is not on screen.
  if (!shown.some((e) => e.name === state.selected)) {
    state.selected = null;
    renderActions();
  }
  $('rows').replaceChildren(...shown.map((entry) => {
    const row = el('tr', null, { className: entry.name === state.selected ? 'selected' : '' });
    row.append(
      el('td', `${entry.is_dir ? '📁' : '📄'}  ${entry.name}`, { title: entry.name }),
      el('td', entry.is_dir ? '' : humanSize(entry.size), { className: 'size' }),
      el('td', formatTime(entry.mtime), { className: 'date' }),
    );
    // Update classes in place: rebuilding the rows would swallow a double click.
    row.onclick = () => {
      state.selected = entry.name;
      for (const other of $('rows').children) other.classList.toggle('selected', other === row);
      renderActions();
    };
    row.ondblclick = () => (!entry.is_dir && MEDIA.test(entry.name) ? preview(entry) : openEntry(entry));
    return row;
  }));
  $('nothing').hidden = shown.length > 0;
  $('nothing').textContent = query ? `No files match "${$('search').value.trim()}"`
    : state.entries.length ? '(only hidden files)' : '(empty folder)';
}

function renderCrumbs() {
  const nodes = [];
  const crumb = (label, path) => {
    const b = el('button', label, { type: 'button', title: path });
    b.onclick = (e) => { e.stopPropagation(); navigate(path); };
    return b;
  };
  nodes.push(crumb(findHost(state.active)?.name || '/', '/'));
  let path = '';
  for (const part of state.cwd.split('/').filter(Boolean)) {
    path += '/' + part;
    nodes.push(el('span', '/', { className: 'muted' }), crumb(part, path));
  }
  $('crumbs').replaceChildren(...nodes);
}

/* ---------- connection ---------- */

async function connect(key) {
  if (!findHost(key)) return false;
  let password = state.passwords.get(key) ?? '';
  if (findHost(key).password_required && !password) {
    const input = field(`Password for ${findHost(key).name}`, '', 'password');
    if (!(await ask({ title: 'Password', body: [input.wrap], ok: 'Connect' }))) return false;
    password = input.input.value;
  }
  const attempt = ++state.attempt;
  if (key !== state.active) {
    state.cwd = '/';
    state.selected = null;
    $('search').value = '';
  }
  state.active = state.chosen = key;
  state.entries = [];
  renderRows();
  state.link = 'connecting';
  status(`Connecting to ${findHost(key).name}…`);
  render();
  try {
    const host = await invoke('connect', { key, password });
    if (attempt !== state.attempt) return false; // the backend discards it
    state.passwords.set(key, password);
    state.host = host;
    state.link = 'on';
    status('Connected.');
    render();
    // After a reconnect, go back to where we were.
    if (!(await navigate(state.cwd))) await navigate('/');
    return true;
  } catch (e) {
    if (attempt !== state.attempt) return false;
    state.link = 'off';
    render();
    status('Connection failed: ' + message(e), true);
    return false;
  }
}

async function disconnect() {
  window.remoteDesktop?.close();
  state.attempt++;
  state.link = 'off';
  render();
  status('Disconnected.');
  await invoke('disconnect').catch(fail);
}

async function reconnect() {
  if (state.link !== 'on') return;
  state.link = 'off';
  render();
  const mine = ++state.attempt;
  let expected = mine;
  for (const wait of [2, 5, 10]) {
    status(`Connection lost. Reconnecting in ${wait}s…`, true);
    await new Promise((r) => setTimeout(r, wait * 1000));
    if (state.attempt !== expected) return; // the user took over
    const ok = await connect(state.active);
    expected++;
    if (ok || state.attempt !== expected) return;
  }
  status('Connection lost. Click Connect to try again.', true);
}

/* ---------- file operations ---------- */

async function navigate(path) {
  const session = state.attempt;
  try {
    const entries = await invoke('list', { path });
    if (session !== state.attempt) return false; // from a previous connection
    if (path !== state.cwd) $('search').value = '';
    // Keep the selection across a refresh.
    if (path !== state.cwd || !entries.some((e) => e.name === state.selected)) state.selected = null;
    state.cwd = path;
    state.entries = entries;
    renderCrumbs();
    renderRows();
    render();
    return true;
  } catch (e) {
    if (session === state.attempt) fail(e);
    return false;
  }
}

const refresh = () => navigate(state.cwd);

/** Runs a change, reports it and reloads the listing. */
async function change(command, args, done) {
  try {
    await invoke(command, args);
    await refresh();
    status(done);
  } catch (e) { fail(e); }
}

// Double-clicking these shows them; other files open in the editor.
const MEDIA = /\.(png|jpe?g|gif|webp|bmp|heic|tiff?|svg|mp4|mov|m4v|mkv|webm|avi|mp3|wav|m4a|aac|flac|ogg|pdf)$/i;

async function preview(entry) {
  status(`Opening ${entry.name}…`);
  try {
    await invoke('preview', { remote: join(state.cwd, entry.name), name: entry.name });
    status(`Previewing ${entry.name}`);
  } catch (e) { fail(e); }
}

function openEntry(entry) {
  const path = join(state.cwd, entry.name);
  if (entry.is_dir) return navigate(path);
  status(`Opening ${entry.name}…`);
  invoke('edit_external', { remote: path, name: entry.name })
    .then(() => status(`Editing ${path} externally. Saving the file uploads it automatically.`))
    .catch(fail);
}

async function upload() {
  try {
    const file = await invoke('pick_file');
    if (!file) return;
    const remote = join(state.cwd, file.name);
    const args = { local: file.path, remote, overwrite: false };
    status(`Uploading ${file.name}…`);
    try {
      await invoke('upload', args);
    } catch (e) {
      if (e.kind !== 'conflict') throw e;
      if (!(await ask({ title: 'Replace file?', body: [e.message], ok: 'Replace', danger: true }))) {
        return status('Upload cancelled.');
      }
      await invoke('upload', { ...args, overwrite: true });
    }
    await refresh();
    status(`Uploaded ${remote}`);
  } catch (e) { fail(e); }
}

async function download() {
  const entry = selectedEntry();
  if (!entry) return;
  status(`Downloading ${entry.name}…`);
  try {
    const saved = await invoke('download', { remote: join(state.cwd, entry.name), name: entry.name });
    status(saved ? `Downloaded to ${saved}` : 'Download cancelled.');
  } catch (e) { fail(e); }
}

async function newFolder() {
  const name = await askName('New folder', '', 'Create');
  if (name) await change('mkdir', { path: join(state.cwd, name) }, `Created ${name}`);
}

async function renameSelected() {
  const entry = selectedEntry();
  if (!entry) return;
  const from = join(state.cwd, entry.name);
  const name = await askName('Rename', entry.name, 'Rename');
  if (name && name !== entry.name) {
    await change('rename', { from, to: join(parentOf(from), name) }, `Renamed to ${name}`);
  }
}

async function deleteSelected() {
  const entry = selectedEntry();
  if (!entry) return;
  const path = join(state.cwd, entry.name);
  const body = [`Delete ${path}?`];
  if (entry.is_dir) body.push('Only empty folders can be deleted.');
  if (await ask({ title: 'Delete', body, ok: 'Delete', danger: true })) {
    await change('delete', { path, isDir: entry.is_dir }, `Deleted ${path}`);
  }
}

/* ---------- built-in editor ---------- */

const isDirty = () => !!state.editor && $('text').value !== state.editor.saved;

function showDirty() {
  const dirty = isDirty();
  $('unsaved').hidden = !dirty;
  $('save').disabled = !dirty;
  invoke('set_dirty', { dirty });
}

async function quickEdit() {
  const entry = selectedEntry();
  if (!entry || entry.is_dir) return;
  const path = join(state.cwd, entry.name);
  status(`Opening ${entry.name}…`);
  try {
    const file = await invoke('read_file', { path });
    $('text').value = file.text;
    // Read back: the textarea normalizes line endings.
    state.editor = { host: state.host, path, stamp: file.stamp, saved: $('text').value, crlf: file.text.includes('\r\n') };
    $('editor-path').textContent = path;
    status(`Opened ${path}`);
    render();
    showDirty();
    $('text').focus();
  } catch (e) { fail(e); }
}

let saving = false;

async function save() {
  const editor = state.editor;
  if (!editor || saving || !isDirty()) return;
  if (state.link !== 'on') return status('Not connected. Your text is kept; save after reconnecting.', true);
  if (state.host !== editor.host) return status(`This file is from host "${editor.host}". Connect to it to save.`, true);
  saving = true;
  const value = $('text').value;
  const text = editor.crlf ? value.replace(/\n/g, '\r\n') : value;
  const args = { path: editor.path, text, stamp: editor.stamp };
  try {
    try {
      editor.stamp = await invoke('save_file', args);
    } catch (e) {
      if (e.kind !== 'conflict') throw e;
      const body = [e.message, 'Overwrite it with your text?'];
      if (!(await ask({ title: 'File changed', body, ok: 'Overwrite', danger: true }))) {
        return status('Not saved.', true);
      }
      editor.stamp = await invoke('save_file', { ...args, stamp: null });
    }
    // Only what was sent counts as saved; typing may have continued.
    editor.saved = value;
    status(`Saved ${editor.path}`);
  } catch (e) {
    fail(e);
  } finally {
    saving = false;
    showDirty();
  }
}

async function closeEditor() {
  if (isDirty() && !(await ask({ title: 'Discard changes?', body: ['This file has unsaved text.'], ok: 'Discard', danger: true }))) {
    return false;
  }
  state.editor = null;
  showDirty();
  render();
  if (state.link === 'on') refresh();
  return true;
}

/* ---------- events ---------- */

async function onEdit({ type, host, remote, message: text }) {
  if (type === 'uploaded') {
    status(`Uploaded changes to ${remote}`);
    if (state.link === 'on' && parentOf(remote) === state.cwd) refresh();
  } else if (type === 'failed') {
    status(`Could not upload ${remote}: ${text}. Your copy is kept and will be retried.`, true);
  } else {
    const overwrite = await ask({
      title: 'File changed on the host',
      body: [text, 'Overwrite it with your saved version?'],
      ok: 'Overwrite', cancel: 'Keep host version', danger: true,
    });
    try {
      const kept = await invoke('resolve_edit', { host, remote, overwrite });
      status(kept ? `Host version kept. Your copy is at ${kept}` : `Uploaded changes to ${remote}`);
    } catch (e) {
      status(`Could not upload ${remote}: ${message(e)}. Your copy is kept and you will be asked again.`, true);
    }
  }
}

$('settings').onclick = openSettings;
$('add-host').onclick = addHost;

// Elsewhere in the sidebar, only the log: it must be reachable with no hosts.
document.querySelector('aside').oncontextmenu = (e) => {
  e.preventDefault();
  showMenu(e.clientX, e.clientY, [logAction()]);
};
document.addEventListener('pointerdown', (e) => { if (!$('menu').contains(e.target)) hideMenu(); });
document.addEventListener('keydown', (e) => { if (e.key === 'Escape') hideMenu(); });
window.addEventListener('blur', hideMenu);
window.addEventListener('resize', hideMenu);
$('back').onclick = () => navigate(parentOf(state.cwd));
$('refresh').onclick = refresh;
$('upload').onclick = upload;
$('mkdir').onclick = newFolder;
$('edit').onclick = () => selectedEntry() && openEntry(selectedEntry());
$('quick').onclick = quickEdit;
$('preview').onclick = () => selectedEntry() && preview(selectedEntry());
$('download').onclick = download;
$('rename').onclick = renameSelected;
$('delete').onclick = deleteSelected;
$('save').onclick = save;
$('close').onclick = closeEditor;
$('text').oninput = showDirty;
$('search').oninput = renderRows;
$('show-hidden').checked = localStorage.getItem('showHidden') === 'true';
$('show-hidden').onchange = () => {
  localStorage.setItem('showHidden', $('show-hidden').checked);
  renderRows();
};

function editPath() {
  $('path').value = state.cwd;
  $('path').hidden = false;
  $('crumbs').hidden = true;
  $('path').select();
  $('path').focus();
}
function endPathEdit() {
  $('path').hidden = true;
  $('crumbs').hidden = false;
}
$('crumbs').onclick = editPath;
$('path').onblur = endPathEdit;
$('path').onkeydown = (e) => {
  if (e.key === 'Enter') { navigate(normalize($('path').value)); endPathEdit(); }
  if (e.key === 'Escape') endPathEdit();
};

document.addEventListener('keydown', (e) => {
  if ($('dialog').open || !$('desktop').hidden) return;
  const mod = e.ctrlKey || e.metaKey;
  const key = e.key.toLowerCase();
  const browsing = state.link === 'on' && !state.editor;
  if (mod && key === 's' && state.editor) { e.preventDefault(); save(); }
  else if (mod && key === 'f' && browsing) { e.preventDefault(); $('search').focus(); }
  else if (mod && key === 'l' && browsing) { e.preventDefault(); editPath(); }
  else if (e.key === 'Escape' && e.target === $('search')) { $('search').value = ''; renderRows(); }
});

listen('log', (e) => log(e.payload));
listen('edit', (e) => onEdit(e.payload));
listen('connection-lost', reconnect);
listen('progress', ({ payload: [label, done, total] }) => {
  status(`${label}: ${humanSize(done)} of ${humanSize(total)}`);
  $('progress').hidden = false;
  $('progress').value = total ? done / total : 0;
});
listen('confirm-quit', async ({ payload }) => {
  if ($('dialog').open) return;
  if (await ask({ title: 'Quit wftp?', body: payload, ok: 'Quit anyway', danger: true })) invoke('quit');
});

invoke('get_hosts')
  .then((list) => {
    applyList(list);
    status(list.hosts.length ? 'Ready. Choose a host and click Connect.' : 'Click "Add host" to begin.');
  })
  .catch(fail);
render();
