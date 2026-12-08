//! The app's saved hosts (`hosts.toml`) and pairing codes.

use base64::Engine;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use serde::{Deserialize, Serialize};
use std::path::{Path, PathBuf};

pub const DEFAULT_SIGNAL: &str = "ws://127.0.0.1:8070";
const PAIRING_PREFIX: &str = "wftp1:";

#[derive(Serialize, Deserialize, Clone, Debug, Default)]
#[serde(default)]
pub struct Host {
    /// Local identifier of this list entry.
    pub key: String,
    /// Label shown in the app.
    pub name: String,
    pub signal: String,
    /// ID the host registered with the signaling server.
    pub id: String,
    pub secret: String,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub stun: Vec<String>,
}

impl Host {
    /// Which machine this is, however the entry is labelled.
    pub fn identity(&self) -> String {
        format!("{}|{}", self.signal, self.id)
    }

    fn tidy(&mut self) -> Result<(), String> {
        self.id = self.id.trim().into();
        self.name = self.name.trim().into();
        self.signal = self.signal.trim().into();
        if self.signal.is_empty() {
            self.signal = DEFAULT_SIGNAL.into();
        }
        if self.name.is_empty() {
            self.name = self.id.clone();
        }
        if self.id.is_empty() || self.secret.is_empty() {
            return Err("A host needs an ID and a secret.".into());
        }
        if !self.signal.starts_with("ws://") && !self.signal.starts_with("wss://") {
            return Err("The signaling server must start with ws:// or wss://".into());
        }
        Ok(())
    }
}

#[derive(Serialize, Deserialize, Clone, Debug, Default)]
#[serde(default)]
pub struct Store {
    /// External editor: app name, path or command. Empty = system default.
    pub editor: String,
    pub hosts: Vec<Host>,
}

fn new_key() -> String {
    let nanos = std::time::UNIX_EPOCH.elapsed().map(|d| d.as_nanos()).unwrap_or(0);
    format!("{nanos:x}")
}

impl Store {
    pub fn host(&self, key: &str) -> Option<&Host> {
        self.hosts.iter().find(|h| h.key == key)
    }

    /// Adds a host, or replaces the entry with the same key. A new entry for a
    /// machine already in the list updates it instead of duplicating it.
    pub fn put(&mut self, mut host: Host) -> Result<String, String> {
        host.tidy()?;
        let existing = self.hosts.iter().position(|h| {
            if host.key.is_empty() { h.identity() == host.identity() } else { h.key == host.key }
        });
        match existing {
            Some(i) => {
                host.key = self.hosts[i].key.clone();
                self.hosts[i] = host.clone();
            }
            None => {
                host.key = new_key();
                self.hosts.push(host.clone());
            }
        }
        Ok(host.key)
    }

    pub fn remove(&mut self, key: &str) {
        self.hosts.retain(|h| h.key != key);
    }
}

/// Reads a code printed by `wftpd -init` or `wftpd -pair`.
pub fn parse_pairing(code: &str) -> Result<Host, String> {
    // Terminals often wrap the code, so ignore any whitespace in it.
    let code: String = code.split_whitespace().collect();
    let body = code
        .strip_prefix(PAIRING_PREFIX)
        .ok_or("That is not a wftp pairing code (it starts with wftp1:).")?;
    let damaged = "The pairing code is damaged or incomplete.";
    let bytes = URL_SAFE_NO_PAD.decode(body).map_err(|_| damaged)?;
    let mut host: Host = serde_json::from_slice(&bytes).map_err(|_| damaged)?;
    if host.signal.is_empty() {
        return Err(damaged.into());
    }
    host.key.clear();
    host.tidy().map_err(|_| damaged)?;
    Ok(host)
}

/// Mirrors the Go side: `$XDG_CONFIG_HOME/wftp` or `~/.config/wftp`
/// (`%AppData%\\wftp` on Windows).
pub fn config_dir() -> PathBuf {
    if cfg!(windows) {
        return dirs::config_dir().unwrap_or_default().join("wftp");
    }
    if let Some(x) = std::env::var_os("XDG_CONFIG_HOME").filter(|v| !v.is_empty()) {
        return PathBuf::from(x).join("wftp");
    }
    dirs::home_dir().unwrap_or_default().join(".config").join("wftp")
}

pub fn store_path() -> PathBuf {
    config_dir().join("hosts.toml")
}

pub fn load() -> Result<Store, String> {
    load_from(&config_dir())
}

fn read<T: serde::de::DeserializeOwned>(path: &Path) -> Result<Option<T>, String> {
    match std::fs::read_to_string(path) {
        // The parse error is not included: it can quote a line with a secret.
        Ok(text) => toml::from_str(&text)
            .map(Some)
            .map_err(|_| format!("{} is not valid; fix or remove it", path.display())),
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => Ok(None),
        Err(e) => Err(format!("{}: {e}", path.display())),
    }
}

/// The single-host file of the `wftp` command and the previous app.
#[derive(Deserialize, Default)]
#[serde(default)]
struct OldClient {
    signal: String,
    secret: String,
    host: String,
    stun: Vec<String>,
    editor: String,
}

fn load_from(dir: &Path) -> Result<Store, String> {
    if let Some(store) = read(&dir.join("hosts.toml"))? {
        return Ok(store);
    }
    // First run: bring over the host that was already configured.
    let old: OldClient = read(&dir.join("client.toml"))?.unwrap_or_default();
    let mut store = Store { editor: old.editor, hosts: Vec::new() };
    if !old.host.is_empty() && old.secret != "CHANGE_ME" {
        let mut host = Host {
            key: "imported".into(),
            id: old.host,
            secret: old.secret,
            signal: old.signal,
            stun: old.stun,
            ..Default::default()
        };
        if host.tidy().is_ok() {
            store.hosts.push(host);
        }
    }
    Ok(store)
}

pub fn save(store: &Store) -> Result<(), String> {
    save_to(&config_dir(), store)
}

fn save_to(dir: &Path, store: &Store) -> Result<(), String> {
    use std::io::Write;
    std::fs::create_dir_all(dir).map_err(|e| e.to_string())?;
    let text = toml::to_string_pretty(store).map_err(|e| e.to_string())?;
    let tmp = dir.join(format!(".hosts-{}.tmp", new_key()));
    let mut opts = std::fs::OpenOptions::new();
    opts.write(true).create_new(true);
    #[cfg(unix)]
    {
        // The file holds secrets: never let it exist world-readable.
        use std::os::unix::fs::OpenOptionsExt;
        opts.mode(0o600);
    }
    // Write aside and swap in, so a crash cannot lose the list.
    opts.open(&tmp)
        .and_then(|mut f| f.write_all(text.as_bytes()).and_then(|()| f.sync_all()))
        .and_then(|()| std::fs::rename(&tmp, dir.join("hosts.toml")))
        .map_err(|e| {
            let _ = std::fs::remove_file(&tmp);
            e.to_string()
        })
}

#[cfg(test)]
mod tests {
    use super::*;

    fn host(id: &str) -> Host {
        Host { id: id.into(), secret: "s".into(), signal: "ws://a".into(), ..Default::default() }
    }

    #[test]
    fn add_edit_remove() {
        let mut s = Store::default();
        let a = s.put(host("a")).unwrap();
        let b = s.put(host("b")).unwrap();
        assert_ne!(a, b);
        // pairing the same machine again updates it
        assert_eq!(s.put(Host { secret: "new".into(), ..host("a") }).unwrap(), a);
        assert_eq!(s.hosts.len(), 2);
        assert_eq!(s.host(&a).unwrap().secret, "new");
        s.remove(&a);
        assert_eq!(s.hosts.len(), 1);
        assert!(s.put(Host { secret: String::new(), ..host("c") }).is_err());
        assert!(s.put(Host { signal: "http://x".into(), ..host("c") }).is_err());
    }

    #[test]
    fn imports_old_config_once() {
        let dir = std::env::temp_dir().join(format!("wftp-config-test-{}", new_key()));
        std::fs::create_dir_all(&dir).unwrap();
        assert!(load_from(&dir).unwrap().hosts.is_empty());
        std::fs::write(dir.join("client.toml"), "host = \"box\"\nsecret = \"s\"\neditor = \"vim\"\n").unwrap();
        let mut store = load_from(&dir).unwrap();
        assert_eq!((store.hosts[0].id.as_str(), store.editor.as_str()), ("box", "vim"));
        // once saved, a removed host does not come back from the old file
        store.hosts.clear();
        save_to(&dir, &store).unwrap();
        assert!(load_from(&dir).unwrap().hosts.is_empty());
        let _ = std::fs::remove_dir_all(dir);
    }

    #[test]
    fn rejects_bad_pairing_codes() {
        for code in ["", "hello", "wftp1:", "wftp1:!!!", "wftp1:e30"] {
            assert!(parse_pairing(code).is_err(), "{code}");
        }
    }
}
