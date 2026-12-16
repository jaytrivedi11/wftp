//! Tauri shell: exposes the connection to the web UI.
#![cfg_attr(not(debug_assertions), windows_subsystem = "windows")]

mod config;
mod desktop;
mod edits;
mod session;
#[cfg(test)]
mod tests;

use config::{Host, Store};
use edits::Edits;
use serde::Serialize;
use session::{Connection, Entry, Expect, OpError, Stamp};
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Arc, Mutex, MutexGuard, TryLockError};
use std::time::{Duration, Instant};
use tauri::ipc::{Channel, InvokeBody, Request, Response};
use tauri::{AppHandle, Emitter, Manager, WindowEvent};
use tauri_plugin_dialog::DialogExt;

/// Lock order, where both are needed: `edits` before `conn`.
#[derive(Default)]
struct AppState {
    conn: Mutex<Option<Connection>>,
    edits: Mutex<Edits>,
    /// The built-in editor holds unsaved text.
    dirty: AtomicBool,
    quitting: AtomicBool,
    /// The process showing codes while a host is being added.
    adding: Mutex<Option<std::process::Child>>,
    /// The Quick Look window that is open, if any.
    viewer: Mutex<Option<std::process::Child>>,
    /// Bumped by every connect and disconnect, so an abandoned attempt that
    /// finishes late is thrown away.
    generation: AtomicU64,
    /// Sends to the remote desktop, while one is open.
    desktop: Mutex<Option<std::sync::mpsc::Sender<Vec<u8>>>>,
}

fn lock<T>(m: &Mutex<T>) -> MutexGuard<'_, T> {
    m.lock().unwrap_or_else(|e| e.into_inner())
}

/// Runs blocking work off the UI thread.
async fn blocking<T: Send + 'static>(
    app: AppHandle,
    f: impl FnOnce(&AppHandle, &AppState) -> Result<T, OpError> + Send + 'static,
) -> Result<T, OpError> {
    tauri::async_runtime::spawn_blocking(move || f(&app, &app.state::<AppState>()))
        .await
        .map_err(|e| OpError::Failed(e.to_string()))?
}

fn not_connected() -> OpError {
    OpError::Failed("not connected".into())
}

/// Drops a dead connection and tells the UI.
fn drop_if_dead(app: &AppHandle, slot: &mut Option<Connection>) {
    if slot.as_ref().is_some_and(|c| !c.alive()) {
        *slot = None;
        let _ = app.emit("connection-lost", ());
    }
}

async fn with_conn<T: Send + 'static>(
    app: AppHandle,
    f: impl FnOnce(&AppHandle, &Connection) -> Result<T, OpError> + Send + 'static,
) -> Result<T, OpError> {
    blocking(app, move |app, state| {
        let mut slot = lock(&state.conn);
        let result = f(app, slot.as_ref().ok_or_else(not_connected)?);
        if matches!(result, Err(OpError::Failed(_))) {
            drop_if_dead(app, &mut slot);
        }
        result
    })
    .await
}

#[derive(Serialize)]
struct HostList {
    hosts: Vec<Host>,
    editor: String,
    path: String,
    default_signal: &'static str,
}

fn host_list(store: Store) -> HostList {
    HostList {
        hosts: store.hosts,
        editor: store.editor,
        path: config::store_path().display().to_string(),
        default_signal: config::DEFAULT_SIGNAL,
    }
}

/// Applies `change` to the saved list. Commands without `async` run one at a
/// time on the main thread, so changes cannot overwrite each other.
fn update<T>(change: impl FnOnce(&mut Store) -> Result<T, String>) -> Result<(T, HostList), String> {
    let mut store = config::load()?;
    let value = change(&mut store)?;
    config::save(&store)?;
    Ok((value, host_list(store)))
}

#[tauri::command]
fn get_hosts() -> Result<HostList, String> {
    config::load().map(host_list)
}

/// Returns the key of the saved entry along with the new list.
#[tauri::command]
fn save_host(host: Host) -> Result<(String, HostList), String> {
    update(|s| s.put(host))
}

#[tauri::command]
fn remove_host(key: String) -> Result<HostList, String> {
    update(|s| {
        s.remove(&key);
        Ok(())
    })
    .map(|(_, list)| list)
}

#[tauri::command]
fn set_editor(editor: String) -> Result<HostList, String> {
    update(|s| {
        s.editor = editor.trim().into();
        Ok(())
    })
    .map(|(_, list)| list)
}

fn stop_adding(state: &AppState) {
    if let Some(mut child) = lock(&state.adding).take() {
        let _ = child.kill();
        let _ = child.wait();
    }
}

/// Shows codes ("pair-code" events) until the owner of a host runs
/// `wftp add CODE`, then returns that host.
#[tauri::command]
async fn add_device(app: AppHandle, signal: String) -> Result<Host, String> {
    tauri::async_runtime::spawn_blocking(move || {
        let state = app.state::<AppState>();
        stop_adding(&state);
        let handle = app.clone();
        session::add_device(
            signal.trim(),
            |child| *lock(&state.adding) = Some(child),
            move |code, seconds| {
                let _ = handle.emit("pair-code", (code, seconds));
            },
        )
    })
    .await
    .map_err(|e| e.to_string())?
}

#[tauri::command]
fn cancel_add(state: tauri::State<AppState>) {
    stop_adding(&state);
}

/// Returns the identity of the machine connected to.
#[tauri::command]
async fn connect(app: AppHandle, key: String, password: Option<String>) -> Result<String, OpError> {
    blocking(app, move |app, state| {
        let store = config::load().map_err(OpError::Failed)?;
        let host = store.host(&key).ok_or_else(|| OpError::Failed("that host was removed".into()))?;
        let app = app.clone();
        let log: session::Log = Arc::new(move |line| {
            let _ = app.emit("log", line);
        });
        let mine = state.generation.fetch_add(1, Ordering::SeqCst) + 1;
        // Close the previous host's connection before opening the next.
        *lock(&state.conn) = None;
        let conn = session::connect(host, password.as_deref().unwrap_or_default(), log).map_err(OpError::Failed)?;
        let mut slot = lock(&state.conn);
        if state.generation.load(Ordering::SeqCst) != mine {
            return Err(OpError::Failed("connection attempt cancelled".into()));
        }
        *slot = Some(conn);
        Ok(host.identity())
    })
    .await
}

#[tauri::command]
async fn disconnect(app: AppHandle) -> Result<(), OpError> {
    blocking(app, |_, state| {
        state.generation.fetch_add(1, Ordering::SeqCst);
        *lock(&state.conn) = None;
        Ok(())
    })
    .await
}

#[tauri::command]
async fn list(app: AppHandle, path: String) -> Result<Vec<Entry>, OpError> {
    with_conn(app, move |_, c| c.list(&path)).await
}

#[derive(Serialize)]
struct TextFile {
    text: String,
    stamp: Stamp,
}

#[tauri::command]
async fn read_file(app: AppHandle, path: String) -> Result<TextFile, OpError> {
    with_conn(app, move |_, c| c.read_text(&path).map(|(text, stamp)| TextFile { text, stamp })).await
}

/// `stamp` is what the file looked like when opened; absent means overwrite.
#[tauri::command]
async fn save_file(app: AppHandle, path: String, text: String, stamp: Option<Stamp>) -> Result<Stamp, OpError> {
    let expect = stamp.map_or(Expect::Any, Expect::Unchanged);
    with_conn(app, move |_, c| {
        c.write(&path, &mut text.as_bytes(), text.len() as u64, expect, &mut |_, _| {})
    })
    .await
}

#[tauri::command]
async fn mkdir(app: AppHandle, path: String) -> Result<(), OpError> {
    with_conn(app, move |_, c| c.mkdir(&path)).await
}

#[tauri::command]
async fn rename(app: AppHandle, from: String, to: String) -> Result<(), OpError> {
    with_conn(app, move |_, c| c.rename(&from, &to)).await
}

#[tauri::command]
async fn delete(app: AppHandle, path: String, is_dir: bool) -> Result<(), OpError> {
    with_conn(app, move |_, c| c.delete(&path, is_dir)).await
}

/// Reports transfer progress to the UI, at most a few times a second.
fn progress(app: &AppHandle, label: String) -> impl FnMut(u64, u64) {
    let app = app.clone();
    let mut last = Instant::now();
    move |done, total| {
        if last.elapsed() >= Duration::from_millis(150) {
            last = Instant::now();
            let _ = app.emit("progress", (label.clone(), done, total));
        }
    }
}

#[derive(Serialize)]
struct Picked {
    path: String,
    name: String,
}

#[tauri::command]
async fn pick_file(app: AppHandle) -> Result<Option<Picked>, OpError> {
    blocking(app, |app, _| {
        let path = app.dialog().file().blocking_pick_file().and_then(|f| f.into_path().ok());
        Ok(path.map(|p| Picked {
            name: p.file_name().unwrap_or_default().to_string_lossy().into_owned(),
            path: p.display().to_string(),
        }))
    })
    .await
}

#[tauri::command]
async fn upload(app: AppHandle, local: PathBuf, remote: String, overwrite: bool) -> Result<(), OpError> {
    let expect = if overwrite { Expect::Any } else { Expect::Absent };
    with_conn(app, move |app, c| {
        let mut report = progress(app, format!("Uploading {remote}"));
        c.upload(&local, &remote, expect, &mut report).map(drop)
    })
    .await
}

/// Returns the saved location, or nothing when the user cancels.
#[tauri::command]
async fn download(app: AppHandle, remote: String, name: String) -> Result<Option<String>, OpError> {
    // Ask first, so the connection is not held while the dialog is open.
    let target = blocking(app.clone(), move |app, _| {
        Ok(app.dialog().file().set_file_name(name).blocking_save_file().and_then(|f| f.into_path().ok()))
    })
    .await?;
    let Some(local) = target else { return Ok(None) };
    with_conn(app, move |app, c| {
        let mut report = progress(app, format!("Downloading {remote}"));
        c.download(&remote, &local, &mut report)?;
        Ok(Some(local.display().to_string()))
    })
    .await
}

/// macOS has no default app for many file types (go.sum, for one), so fall
/// back to the default text editor.
fn open_as_text(file: &Path) -> bool {
    cfg!(target_os = "macos") && Command::new("open").arg("-t").arg(file).status().is_ok_and(|s| s.success())
}

/// Opens `file` with `editor`, or the system default app when `editor` is empty.
fn launch_editor(editor: &str, file: &Path) -> Result<(), String> {
    let editor = editor.trim();
    if editor.is_empty() {
        return open::that_detached(file)
            .or_else(|e| if open_as_text(file) { Ok(()) } else { Err(e) })
            .map_err(|e| format!("could not open the file: {e}. Set an editor in Settings."));
    }
    let mut cmd = if cfg!(target_os = "macos") && (editor.ends_with(".app") || !editor.contains('/')) {
        let mut c = Command::new("open");
        c.args(["-a", editor]);
        c
    } else {
        Command::new(editor)
    };
    let mut child = cmd.arg(file).spawn().map_err(|e| format!("could not start editor '{editor}': {e}"))?;
    std::thread::spawn(move || {
        let _ = child.wait();
    });
    Ok(())
}

#[tauri::command]
async fn edit_external(app: AppHandle, remote: String, name: String) -> Result<(), OpError> {
    blocking(app, move |app, state| {
        // The name comes from the host: never let it leave the edit folder.
        let name = Path::new(&name)
            .file_name()
            .ok_or_else(|| OpError::Failed("unusable file name".into()))?
            .to_owned();
        let editor = config::load().map_err(OpError::Failed)?.editor;
        let mut edits = lock(&state.edits);
        let mut slot = lock(&state.conn);
        let conn = slot.as_ref().ok_or_else(not_connected)?;
        let root = config::config_dir().join("edits");
        let mut report = progress(app, format!("Downloading {remote}"));
        let local = match edits.open(conn, &remote, &name, &root, &mut report) {
            Ok(local) => local,
            Err(e) => {
                drop_if_dead(app, &mut slot);
                return Err(e);
            }
        };
        launch_editor(&editor, &local).map_err(OpError::Failed)
    })
    .await
}

/// Read-only copies for the viewer. Removed when the app starts and quits.
fn preview_dir() -> PathBuf {
    config::config_dir().join("previews")
}

fn close_viewer(state: &AppState) {
    if let Some(mut child) = lock(&state.viewer).take() {
        let _ = child.kill();
        let _ = child.wait();
    }
}

/// Shows `file` without running or changing it.
fn show(state: &AppState, file: &Path) -> Result<(), String> {
    if cfg!(target_os = "macos") {
        close_viewer(state);
        let child = Command::new("qlmanage")
            .arg("-p")
            .arg(file)
            .stdout(std::process::Stdio::null())
            .stderr(std::process::Stdio::null())
            .spawn()
            .map_err(|e| format!("could not start Quick Look: {e}"))?;
        *lock(&state.viewer) = Some(child);
        return Ok(());
    }
    // Elsewhere the default app is used, which would run a program or script.
    const VIEWABLE: &[&str] = &[
        "png", "jpg", "jpeg", "gif", "webp", "bmp", "svg", "mp4", "mov", "mkv", "webm", "avi", "mp3", "wav", "m4a",
        "flac", "ogg", "pdf", "doc", "docx", "ppt", "pptx", "xls", "xlsx", "odt", "odp", "ods", "txt",
    ];
    let ext = file.extension().and_then(|e| e.to_str()).unwrap_or_default().to_lowercase();
    if !VIEWABLE.contains(&ext.as_str()) {
        return Err("there is no viewer for this type of file".into());
    }
    open::that_detached(file).map_err(|e| format!("could not open the file: {e}"))
}

#[tauri::command]
async fn preview(app: AppHandle, remote: String, name: String) -> Result<(), OpError> {
    // The name comes from the host: never let it leave the preview folder.
    let name = Path::new(&name)
        .file_name()
        .ok_or_else(|| OpError::Failed("unusable file name".into()))?
        .to_owned();
    let id = std::time::UNIX_EPOCH.elapsed().map(|d| d.as_nanos()).unwrap_or(0);
    let local = preview_dir().join(id.to_string()).join(name);
    let target = local.clone();
    with_conn(app.clone(), move |app, c| {
        std::fs::create_dir_all(target.parent().unwrap_or(&target)).map_err(|e| OpError::Failed(e.to_string()))?;
        let mut report = progress(app, format!("Downloading {remote}"));
        c.download(&remote, &target, &mut report).map(drop)
    })
    .await?;
    blocking(app, move |_, state| show(state, &local).map_err(OpError::Failed)).await
}

#[tauri::command]
async fn resolve_edit(app: AppHandle, host: String, remote: String, overwrite: bool) -> Result<Option<String>, OpError> {
    blocking(app, move |_, state| {
        let mut edits = lock(&state.edits);
        let slot = lock(&state.conn);
        let kept = edits.resolve(slot.as_ref(), &host, &remote, overwrite)?;
        Ok(kept.map(|p| p.display().to_string()))
    })
    .await
}

#[tauri::command]
async fn desktop_open(app: AppHandle, on_data: Channel<Response>) -> Result<(), OpError> {
    blocking(app, move |_, state| {
        let (addr, secret) = lock(&state.conn).as_ref().ok_or_else(not_connected)?.gateway.clone();
        let tx = desktop::open(addr, &secret, desktop::VNC_PORT, move |data| {
            let _ = on_data.send(Response::new(data.to_vec()));
        })
        .map_err(OpError::Failed)?;
        *lock(&state.desktop) = Some(tx);
        Ok(())
    })
    .await
}

// Not async: what is typed has to arrive in order.
#[tauri::command]
fn desktop_send(state: tauri::State<AppState>, request: Request<'_>) -> Result<(), String> {
    let InvokeBody::Raw(data) = request.body() else {
        return Err("expected bytes".into());
    };
    let slot = lock(&state.desktop);
    let tx = slot.as_ref().ok_or("the remote desktop is closed")?;
    tx.send(data.clone()).map_err(|_| "the remote desktop is closed".into())
}

#[tauri::command]
fn desktop_close(state: tauri::State<AppState>) {
    *lock(&state.desktop) = None;
}

#[tauri::command]
fn set_dirty(state: tauri::State<AppState>, dirty: bool) {
    state.dirty.store(dirty, Ordering::SeqCst);
}

#[tauri::command]
fn quit(app: AppHandle) {
    app.state::<AppState>().quitting.store(true, Ordering::SeqCst);
    app.exit(0);
}

/// What would be lost by quitting now. Must not block the UI thread.
fn quit_warnings(state: &AppState) -> Vec<String> {
    let mut warnings = Vec::new();
    if state.dirty.load(Ordering::SeqCst) {
        warnings.push("The editor has unsaved text.".to_string());
    }
    if matches!(state.conn.try_lock(), Err(TryLockError::WouldBlock)) {
        warnings.push("An operation is still running.".to_string());
    }
    if let Ok(edits) = state.edits.try_lock() {
        for path in edits.unsynced() {
            warnings.push(format!("Not uploaded yet (the local copy is kept): {path}"));
        }
    }
    warnings
}

/// Uploads external edits and notices a dead link.
fn background(app: AppHandle) {
    let mut checked = Instant::now();
    loop {
        std::thread::sleep(Duration::from_millis(500));
        let state = app.state::<AppState>();
        let mut edits = lock(&state.edits);
        // Skip this round rather than queue behind a long transfer.
        let Ok(mut slot) = state.conn.try_lock() else { continue };
        let events = slot.as_ref().map(|c| edits.tick(c)).unwrap_or_default();
        let failed = events.iter().any(|e| matches!(e, edits::EditEvent::Failed { .. }));
        for e in events {
            let _ = app.emit("edit", e);
        }
        if failed || checked.elapsed() >= Duration::from_secs(10) {
            checked = Instant::now();
            drop_if_dead(&app, &mut slot);
        }
    }
}

fn main() {
    let app = tauri::Builder::default()
        .plugin(tauri_plugin_dialog::init())
        .manage(AppState::default())
        .invoke_handler(tauri::generate_handler![
            get_hosts, save_host, remove_host, set_editor, add_device, cancel_add, connect, disconnect, list, read_file, save_file, mkdir,
            rename, delete, pick_file, upload, download, edit_external, preview, resolve_edit, set_dirty,
            quit, desktop_open, desktop_send, desktop_close
        ])
        .setup(|app| {
            let _ = std::fs::remove_dir_all(preview_dir());
            let handle = app.handle().clone();
            std::thread::spawn(move || background(handle));
            Ok(())
        })
        .on_window_event(|window, event| {
            if let WindowEvent::CloseRequested { api, .. } = event {
                let warnings = quit_warnings(&window.state::<AppState>());
                if !warnings.is_empty() {
                    api.prevent_close();
                    let _ = window.emit("confirm-quit", warnings);
                }
            }
        })
        .build(tauri::generate_context!())
        .expect("failed to start wftp");

    app.run(|app, event| match event {
        // Cmd+Q and the Dock menu do not close the window first.
        tauri::RunEvent::ExitRequested { api, .. } => {
            let state = app.state::<AppState>();
            let warnings = quit_warnings(&state);
            if !state.quitting.load(Ordering::SeqCst) && !warnings.is_empty() {
                api.prevent_exit();
                let _ = app.emit("confirm-quit", warnings);
            }
        }
        tauri::RunEvent::Exit => {
            let state = app.state::<AppState>();
            stop_adding(&state);
            close_viewer(&state);
            let _ = std::fs::remove_dir_all(preview_dir());
            if let Ok(mut edits) = state.edits.try_lock() {
                edits.clean_up();
            }
            // Stop the gateway process.
            if let Ok(mut conn) = state.conn.try_lock() {
                *conn = None;
            }
        }
        _ => {}
    });
}
