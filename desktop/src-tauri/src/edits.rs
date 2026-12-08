//! Files opened in an external editor. Saved changes are uploaded
//! automatically, and a local copy is never deleted while it holds changes the
//! host does not have.

use crate::session::{Connection, Expect, OpError, Stamp};
use serde::Serialize;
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
    Conflict { remote: String, message: String },
}

#[derive(Default)]
pub struct Edits(Vec<Edit>);

impl Edits {
    /// The local copy of a file that is already being edited.
    pub fn local_for(&self, host: &str, remote: &str) -> Option<PathBuf> {
        self.0
            .iter()
            .find(|e| e.host == host && e.remote == remote && e.unsynced())
            .map(|e| e.local.clone())
    }

    /// Starts watching a freshly downloaded copy.
    pub fn add(&mut self, host: &str, remote: &str, local: PathBuf, base: Stamp) {
        let Some(synced) = version(&local) else { return };
        // Any older copy of this file has no unsent changes (see local_for).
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
                    events.push(EditEvent::Conflict { remote, message });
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
    /// the host's version, so they can still recover their changes.
    pub fn resolve(&mut self, conn: &Connection, remote: &str, overwrite: bool) -> Result<Option<PathBuf>, OpError> {
        let Some(i) = self.0.iter().position(|e| e.host == conn.host && e.remote == remote) else {
            return Ok(None);
        };
        if !overwrite {
            return Ok(Some(self.0.remove(i).local));
        }
        let e = &mut self.0[i];
        let current = version(&e.local)
            .ok_or_else(|| OpError::Failed("the local copy is missing".into()))?;
        e.base = conn.upload(&e.local, &e.remote, Expect::Any, &mut |_, _| {})?;
        e.synced = current;
        e.blocked = false;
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
