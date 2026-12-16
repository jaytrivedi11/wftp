//! Files opened in an external editor. Saved changes are uploaded
//! automatically, and a local copy is never deleted while it holds changes the
//! host does not have.

use crate::session::{Connection, Expect, OpError, Stamp};
use serde::Serialize;
use std::ffi::OsStr;
use std::path::{Path, PathBuf};
use std::time::{Duration, Instant, SystemTime};

/// A save is uploaded once the file has stayed unchanged this long.
const SETTLE: Duration = Duration::from_millis(600);
const RETRY: Duration = Duration::from_secs(5);

type Version = (SystemTime, u64);

fn version(p: &Path) -> Option<Version> {
    let m = std::fs::metadata(p).ok()?;
    Some((m.modified().ok()?, m.len()))
}

struct Edit {
    host: String,
    remote: String,
    local: PathBuf,
    /// The remote file our local copy is based on.
    base: Stamp,
    /// The local version the host already has.
    synced: Version,
    seen: Option<(Version, Instant)>,
    retry_at: Option<Instant>,
    /// Waiting for the user to decide about a remote change.
    blocked: bool,
}

impl Edit {
    fn unsynced(&self) -> bool {
        version(&self.local).is_some_and(|v| v != self.synced)
    }
}

#[derive(Serialize, Clone, Debug)]
#[serde(tag = "type", rename_all = "lowercase")]
pub enum EditEvent {
    Uploaded { remote: String },
    Failed { remote: String, message: String },
    Conflict { host: String, remote: String, message: String },
}

#[derive(Default)]
pub struct Edits(Vec<Edit>);

impl Edits {
    fn position(&self, host: &str, remote: &str) -> Option<usize> {
        self.0.iter().position(|e| e.host == host && e.remote == remote)
    }

    /// Returns the local copy to hand to the editor. A file keeps the same
    /// local path for as long as it is watched, so that saves from an editor
    /// window opened earlier are still uploaded.
    pub fn open(
        &mut self,
        conn: &Connection,
        remote: &str,
        name: &OsStr,
        root: &Path,
        progress: &mut dyn FnMut(u64, u64),
    ) -> Result<PathBuf, OpError> {
        let io = |e: std::io::Error| OpError::Failed(e.to_string());
        let Some(i) = self.position(&conn.host, remote) else {
            let id = std::time::UNIX_EPOCH.elapsed().map(|d| d.as_nanos()).unwrap_or(0);
            let dir = root.join(id.to_string());
            std::fs::create_dir_all(&dir).map_err(io)?;
            let local = dir.join(name);
            let base = conn.download(remote, &local, progress).inspect_err(|_| {
                let _ = std::fs::remove_dir_all(&dir);
            })?;
            self.add(&conn.host, remote, local.clone(), base);
            return Ok(local);
        };
        let e = &mut self.0[i];
        // Keep unsent changes instead of downloading over them.
        if e.unsynced() {
            return Ok(e.local.clone());
        }
        // Otherwise bring the copy up to date in place.
        if let Some(dir) = e.local.parent() {
            std::fs::create_dir_all(dir).map_err(io)?;
        }
        let fresh = e.local.with_file_name(".wftp-incoming");
        let base = conn.download(remote, &fresh, progress)?;
        // The editor may have saved while we were downloading.
        if e.unsynced() {
            let _ = std::fs::remove_file(&fresh);
            return Ok(e.local.clone());
        }
        std::fs::rename(&fresh, &e.local).map_err(io)?;
        e.synced = version(&e.local).ok_or_else(|| OpError::Failed("the local copy is missing".into()))?;
        e.base = base;
        e.seen = None;
        e.blocked = false;
        Ok(e.local.clone())
    }

    /// Starts watching a freshly downloaded copy.
    pub fn add(&mut self, host: &str, remote: &str, local: PathBuf, base: Stamp) {
        let Some(synced) = version(&local) else { return };
        self.0.retain(|e| !(e.host == host && e.remote == remote));
        self.0.push(Edit {
            host: host.into(),
            remote: remote.into(),
            local,
            base,
            synced,
            seen: None,
            retry_at: None,
            blocked: false,
        });
    }

    /// Uploads whatever has been saved since the last call.
    pub fn tick(&mut self, conn: &Connection) -> Vec<EditEvent> {
        let mut events = Vec::new();
        let now = Instant::now();
        for e in self.0.iter_mut().filter(|e| e.host == conn.host && !e.blocked) {
            let Some(current) = version(&e.local) else { continue }; // mid atomic save
            if current == e.synced {
                continue;
            }
            match e.seen {
                Some((v, since)) if v == current => {
                    if since.elapsed() < SETTLE || e.retry_at.is_some_and(|t| now < t) {
                        continue;
                    }
                }
                _ => {
                    e.seen = Some((current, now));
                    e.retry_at = None;
                    continue;
                }
            }
            let remote = e.remote.clone();
            match conn.upload(&e.local, &e.remote, Expect::Unchanged(e.base), &mut |_, _| {}) {
                Ok(stamp) => {
                    e.base = stamp;
                    e.synced = current;
                    e.retry_at = None;
                    events.push(EditEvent::Uploaded { remote });
                }
                Err(OpError::Conflict(message)) => {
                    e.blocked = true;
                    events.push(EditEvent::Conflict { host: e.host.clone(), remote, message });
                }
                Err(OpError::Failed(message)) => {
                    // `synced` is unchanged, so this is tried again.
                    if e.retry_at.is_none() {
                        events.push(EditEvent::Failed { remote, message });
                    }
                    e.retry_at = Some(Instant::now() + RETRY);
                }
            }
        }
        events
    }

    /// Answers a conflict. Returns the local copy's path when the user keeps
    /// the host's version, so they can still recover their changes. If the
    /// answer cannot be carried out, the user is asked again later.
    pub fn resolve(
        &mut self,
        conn: Option<&Connection>,
        host: &str,
        remote: &str,
        overwrite: bool,
    ) -> Result<Option<PathBuf>, OpError> {
        let Some(i) = self.position(host, remote) else {
            return Err(OpError::Failed(format!("{remote} is no longer being edited")));
        };
        if !overwrite {
            return Ok(Some(self.0.remove(i).local));
        }
        let e = &mut self.0[i];
        // Unblocked whatever happens: the next upload finds the conflict again.
        e.blocked = false;
        e.retry_at = Some(Instant::now() + RETRY);
        let conn = conn
            .filter(|c| c.host == host)
            .ok_or_else(|| OpError::Failed("not connected to the host of this file".into()))?;
        let current = version(&e.local)
            .ok_or_else(|| OpError::Failed("the local copy is missing".into()))?;
        e.base = conn.upload(&e.local, &e.remote, Expect::Any, &mut |_, _| {})?;
        e.synced = current;
        e.retry_at = None;
        Ok(None)
    }

    pub fn unsynced(&self) -> Vec<String> {
        self.0.iter().filter(|e| e.unsynced()).map(|e| e.local.display().to_string()).collect()
    }

    /// Deletes the local copies the host already has.
    pub fn clean_up(&mut self) {
        self.0.retain(|e| {
            if e.unsynced() {
                return true;
            }
            if let Some(dir) = e.local.parent() {
                let _ = std::fs::remove_dir_all(dir);
            }
            false
        });
    }
}
