//! The connection to the host: owns the `wftp` gateway process and the SFTP
//! session. Independent of the UI so it can be tested on its own.

use crate::config::{self, Host};
use serde::{Deserialize, Serialize};
use ssh2::{ErrorCode, FileStat, RenameFlags, Session, Sftp};
use std::io::{BufRead, BufReader, Read, Write};
use std::net::{SocketAddr, TcpStream};
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::sync::Arc;
use std::sync::mpsc;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

/// Largest file the built-in editor will load.
const MAX_EDIT_BYTES: u64 = 5 * 1024 * 1024;
/// Large buffers let libssh2 keep several requests in flight.
const CHUNK: usize = 256 * 1024;
const SFTP_NO_SUCH_FILE: i32 = 2;

pub type Log = Arc<dyn Fn(String) + Send + Sync>;

#[derive(Serialize, Clone, Debug)]
pub struct Entry {
    pub name: String,
    pub is_dir: bool,
    pub size: u64,
    pub mtime: Option<u64>,
}

/// What a remote file looked like when we last saw it.
#[derive(Serialize, Deserialize, Clone, Copy, Debug, PartialEq)]
pub struct Stamp {
    pub size: u64,
    pub mtime: u64,
}

impl Stamp {
    fn of(st: &FileStat) -> Self {
        Stamp { size: st.size.unwrap_or(0), mtime: st.mtime.unwrap_or(0) }
    }
}

/// What the destination of a write is allowed to look like.
#[derive(Clone, Copy, Debug)]
pub enum Expect {
    /// Nothing may be there yet.
    Absent,
    /// It must not have changed since we read it.
    Unchanged(Stamp),
    /// The user agreed to replace whatever is there.
    Any,
}

#[derive(Serialize, Debug)]
#[serde(tag = "kind", content = "message", rename_all = "lowercase")]
pub enum OpError {
    /// The destination is not what the caller expected; ask the user.
    Conflict(String),
    Failed(String),
}

impl std::fmt::Display for OpError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            OpError::Conflict(m) | OpError::Failed(m) => f.write_str(m),
        }
    }
}

fn failed(ctx: &str, e: impl std::fmt::Display) -> OpError {
    OpError::Failed(format!("{ctx}: {e}"))
}

/// Kills the gateway process when dropped.
struct Gateway(Child);

impl Drop for Gateway {
    fn drop(&mut self) {
        let _ = self.0.kill();
        let _ = self.0.wait();
    }
}

pub struct Connection {
    /// `Host::identity` of the machine.
    pub host: String,
    // Field order matters: the SFTP session must close before the gateway dies.
    sftp: Sftp,
    _session: Session,
    _gateway: Gateway,
    /// Where the local gateway listens, and its password.
    pub gateway: (SocketAddr, String),
}

pub fn find_gateway() -> Option<PathBuf> {
    let name = if cfg!(windows) { "wftp.exe" } else { "wftp" };
    let mut candidates: Vec<PathBuf> = Vec::new();
    if let Some(p) = std::env::var_os("WFTP_BIN") {
        candidates.push(PathBuf::from(p));
    }
    if let Ok(exe) = std::env::current_exe() {
        // Next to the app, or in the repository's bin/ during development.
        for dir in exe.ancestors().skip(1).take(7) {
            candidates.push(dir.join(name));
            candidates.push(dir.join("bin").join(name));
        }
    }
    if let Some(paths) = std::env::var_os("PATH") {
        candidates.extend(std::env::split_paths(&paths).map(|d| d.join(name)));
    }
    candidates.into_iter().find(|p| p.is_file())
}

/// Runs `wftp client add`, which shows a new code every minute until a host
/// accepts one. `started` receives the process so that it can be cancelled.
pub fn add_device(
    signal: &str,
    started: impl FnOnce(Child),
    mut show: impl FnMut(String, u64),
) -> Result<Host, String> {
    #[derive(Deserialize)]
    struct Line {
        code: Option<String>,
        seconds: Option<u64>,
        host: Option<Host>,
    }
    let bin = find_gateway().ok_or("could not find the 'wftp' program")?;
    let mut cmd = Command::new(bin);
    cmd.args(["client", "add", "--json", "--signal", signal]);
    cmd.arg("--config").arg(config::config_dir().join("app-gateway.unused"));
    #[cfg(windows)]
    {
        use std::os::windows::process::CommandExt;
        cmd.creation_flags(0x0800_0000); // CREATE_NO_WINDOW
    }
    let mut child = cmd
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .map_err(|e| format!("start wftp: {e}"))?;
    let stdout = child.stdout.take().ok_or("wftp has no output")?;
    let mut stderr = child.stderr.take().ok_or("wftp has no log output")?;
    started(child);
    for line in BufReader::new(stdout).lines().map_while(Result::ok) {
        let Ok(line) = serde_json::from_str::<Line>(&line) else { continue };
        if let Some(host) = line.host {
            return Ok(host);
        }
        if let Some(code) = line.code {
            show(code, line.seconds.unwrap_or(60));
        }
    }
    let mut message = String::new();
    let _ = stderr.read_to_string(&mut message);
    let message = message.trim();
    Err(if message.is_empty() { "adding was cancelled".into() } else { message.into() })
}

/// Starts a private gateway on a free port and returns the address it reports,
/// so the secret is only ever sent to a process we started ourselves.
fn start_gateway(cfg: &Host, password: &str, log: Log) -> Result<(Gateway, SocketAddr), String> {
    let bin = find_gateway().ok_or(
        "could not find the 'wftp' program (run `make build`, put it on PATH, or set WFTP_BIN)",
    )?;
    log(format!("starting gateway: {}", bin.display()));
    let mut cmd = Command::new(&bin);
    // Everything is passed explicitly; point -config at a file that does not
    // exist so the command line tool's own settings are not mixed in.
    cmd.arg("connect");
    cmd.arg("-config").arg(config::config_dir().join("app-gateway.unused"));
    cmd.args(["-signal", &cfg.signal, "-host", &cfg.id, "-listen", "127.0.0.1:0"]);
    for s in &cfg.stun {
        cmd.args(["-stun", s]);
    }
    #[cfg(windows)]
    {
        use std::os::windows::process::CommandExt;
        cmd.creation_flags(0x0800_0000); // CREATE_NO_WINDOW
    }
    let mut child = cmd
        // via the environment so it does not show up in the process list
        .env("WFTP_SECRET", &cfg.secret)
        .env("WFTP_DEVICE", &cfg.device)
        .env("WFTP_PASSWORD", password)
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::piped())
        .spawn()
        .map_err(|e| format!("start gateway: {e}"))?;
    let stderr = child.stderr.take().ok_or("gateway has no log output")?;
    let gateway = Gateway(child);

    let (tx, rx) = mpsc::channel();
    std::thread::spawn(move || {
        for line in BufReader::new(stderr).lines().map_while(Result::ok) {
            if line.contains("SFTP gateway ready") {
                let addr = line
                    .split_whitespace()
                    .find_map(|f| f.strip_prefix("addr="))
                    .and_then(|a| a.parse::<SocketAddr>().ok());
                if let Some(a) = addr {
                    let _ = tx.send(a);
                }
            }
            log(format!("[wftp] {line}"));
        }
    });
    let addr = rx
        .recv_timeout(Duration::from_secs(10))
        .map_err(|_| "the gateway did not start; see the log".to_string())?;
    Ok((gateway, addr))
}

pub fn connect(cfg: &Host, password: &str, log: Log) -> Result<Connection, String> {
    if cfg.device.is_empty() {
        return Err("this host was saved by an older version: remove it and add it again".into());
    }
    let (gateway, addr) = start_gateway(cfg, password, log.clone())?;
    log("connecting to host over WebRTC (this can take a few seconds)...".into());
    let tcp = TcpStream::connect_timeout(&addr, Duration::from_secs(5))
        .map_err(|e| format!("connect gateway: {e}"))?;
    let mut session = Session::new().map_err(|e| e.to_string())?;
    session.set_tcp_stream(tcp);
    // Opening the SFTP channel makes the gateway dial the host, so allow time.
    session.set_timeout(60_000);
    session.handshake().map_err(|e| format!("ssh handshake: {e}"))?;
    session
        .userauth_password("wftp", &cfg.secret)
        .map_err(|e| format!("gateway login: {e}"))?;
    let sftp = session.sftp().map_err(|e| {
        format!("could not reach host (access removed or expired, wrong password, host offline, or blocked network): {e}")
    })?;
    Ok(Connection { host: cfg.identity(), sftp, _session: session, _gateway: gateway, gateway: (addr, cfg.secret.clone()) })
}

/// Remote paths always use "/", whatever the local platform is.
fn sibling(path: &str, name: &str) -> String {
    match path.rfind('/') {
        Some(i) => format!("{}/{name}", &path[..i]),
        None => name.to_string(),
    }
}

fn unique() -> u128 {
    SystemTime::now().duration_since(UNIX_EPOCH).map(|d| d.as_nanos()).unwrap_or(0)
}

fn copy(
    src: &mut dyn Read,
    dst: &mut dyn Write,
    total: u64,
    progress: &mut dyn FnMut(u64, u64),
) -> std::io::Result<()> {
    let mut buf = vec![0; CHUNK];
    let mut done = 0;
    loop {
        let n = match src.read(&mut buf) {
            Ok(0) => return dst.flush(),
            Ok(n) => n,
            Err(e) if e.kind() == std::io::ErrorKind::Interrupted => continue,
            Err(e) => return Err(e),
        };
        dst.write_all(&buf[..n])?;
        done += n as u64;
        progress(done, total);
    }
}

impl Connection {
    /// False once the link to the host is gone.
    pub fn alive(&self) -> bool {
        self.sftp.stat(Path::new("/")).is_ok()
    }

    /// `Ok(None)` when nothing exists at `path`.
    fn lstat(&self, path: &str) -> Result<Option<FileStat>, OpError> {
        match self.sftp.lstat(Path::new(path)) {
            Ok(st) => Ok(Some(st)),
            Err(e) if e.code() == ErrorCode::SFTP(SFTP_NO_SUCH_FILE) => Ok(None),
            Err(e) => Err(failed("stat", e)),
        }
    }

    pub fn list(&self, path: &str) -> Result<Vec<Entry>, OpError> {
        let mut entries: Vec<Entry> = self
            .sftp
            .readdir(Path::new(path))
            .map_err(|e| failed("list", e))?
            .into_iter()
            .filter_map(|(p, st)| {
                let name = p.file_name()?.to_string_lossy().into_owned();
                Some(Entry { name, is_dir: st.is_dir(), size: st.size.unwrap_or(0), mtime: st.mtime })
            })
            .collect();
        entries.sort_by_cached_key(|e| (!e.is_dir, e.name.to_lowercase()));
        Ok(entries)
    }

    pub fn read_text(&self, path: &str) -> Result<(String, Stamp), OpError> {
        let st = self.sftp.stat(Path::new(path)).map_err(|e| failed("stat", e))?;
        let f = self.sftp.open(Path::new(path)).map_err(|e| failed("open", e))?;
        let mut buf = Vec::new();
        f.take(MAX_EDIT_BYTES + 1).read_to_end(&mut buf).map_err(|e| failed("read", e))?;
        if buf.len() as u64 > MAX_EDIT_BYTES {
            return Err(OpError::Failed("file is larger than 5 MB; use Download instead".into()));
        }
        let text = String::from_utf8(buf)
            .map_err(|_| OpError::Failed("not a UTF-8 text file; use Download instead".into()))?;
        Ok((text, Stamp::of(&st)))
    }

    fn check(&self, path: &str, expect: Expect) -> Result<Option<FileStat>, OpError> {
        let current = self.lstat(path)?;
        // For a symlink, compare the file it points to.
        let seen = match &current {
            Some(st) if st.file_type().is_symlink() => {
                self.sftp.stat(Path::new(path)).ok().map(|s| Stamp::of(&s))
            }
            other => other.as_ref().map(Stamp::of),
        };
        if current.as_ref().is_some_and(|st| st.is_dir()) {
            return Err(OpError::Failed(format!("{path} is a folder")));
        }
        match expect {
            Expect::Absent if current.is_some() => {
                Err(OpError::Conflict(format!("{path} already exists on the host.")))
            }
            Expect::Unchanged(old) if seen != Some(old) => Err(OpError::Conflict(format!(
                "{path} was changed or removed on the host since you opened it."
            ))),
            _ => Ok(current),
        }
    }

    /// Writes `src` to `path` so that a dropped link never leaves a partial
    /// file: the data goes to a temporary file first and is swapped in only
    /// when it is complete.
    pub fn write(
        &self,
        path: &str,
        src: &mut dyn Read,
        total: u64,
        expect: Expect,
        progress: &mut dyn FnMut(u64, u64),
    ) -> Result<Stamp, OpError> {
        let current = self.check(path, expect)?;
        let target = Path::new(path);

        if current.as_ref().is_some_and(|st| st.file_type().is_symlink()) {
            // Swapping would replace the link itself, so write through it.
            let mut f = self.sftp.create(target).map_err(|e| failed("create", e))?;
            copy(src, &mut f, total, progress).map_err(|e| failed("write", e))?;
            f.close().map_err(|e| failed("close", e))?;
        } else {
            let id = unique();
            let part = sibling(path, &format!(".wftp-part-{id}"));
            let part_path = Path::new(&part);
            let result = (|| {
                let mut f = self.sftp.create(part_path).map_err(|e| failed("create", e))?;
                copy(src, &mut f, total, progress).map_err(|e| failed("write", e))?;
                f.close().map_err(|e| failed("close", e))?;
                // The file may have changed while we were sending.
                let current = self.check(path, expect)?;
                self.swap_in(&part, path, current, id)
            })();
            if let Err(e) = result {
                let _ = self.sftp.unlink(part_path);
                return Err(e);
            }
        }
        let st = self.sftp.stat(target).map_err(|e| failed("stat", e))?;
        Ok(Stamp::of(&st))
    }

    /// Moves the finished `part` file to `path`. SFTP rename does not replace,
    /// so an existing file is set aside first and restored if anything fails.
    fn swap_in(&self, part: &str, path: &str, current: Option<FileStat>, id: u128) -> Result<(), OpError> {
        let flags = Some(RenameFlags::empty());
        let (part, target) = (Path::new(part), Path::new(path));
        let Some(old) = current else {
            return self.sftp.rename(part, target, flags).map_err(|e| failed("save", e));
        };
        if let Some(perm) = old.perm {
            let keep = FileStat { size: None, uid: None, gid: None, perm: Some(perm & 0o777), atime: None, mtime: None };
            let _ = self.sftp.setstat(part, keep);
        }
        let backup = sibling(path, &format!(".wftp-old-{id}"));
        let backup_path = Path::new(&backup);
        self.sftp.rename(target, backup_path, flags).map_err(|e| failed("save", e))?;
        if let Err(e) = self.sftp.rename(part, target, flags) {
            if self.sftp.rename(backup_path, target, flags).is_err() {
                return Err(OpError::Failed(format!("save: {e}. The previous version is at {backup}")));
            }
            return Err(failed("save", e));
        }
        let _ = self.sftp.unlink(backup_path);
        Ok(())
    }

    pub fn upload(
        &self,
        local: &Path,
        remote: &str,
        expect: Expect,
        progress: &mut dyn FnMut(u64, u64),
    ) -> Result<Stamp, OpError> {
        let mut src = std::fs::File::open(local).map_err(|e| failed("open local file", e))?;
        let total = src.metadata().map(|m| m.len()).unwrap_or(0);
        self.write(remote, &mut src, total, expect, progress)
    }

    /// Downloads into a temporary file first, so a failure leaves any existing
    /// local file untouched.
    pub fn download(
        &self,
        remote: &str,
        local: &Path,
        progress: &mut dyn FnMut(u64, u64),
    ) -> Result<Stamp, OpError> {
        let st = self.sftp.stat(Path::new(remote)).map_err(|e| failed("stat", e))?;
        let stamp = Stamp::of(&st);
        let mut src = self.sftp.open(Path::new(remote)).map_err(|e| failed("open", e))?;
        let part = local.with_file_name(format!(".wftp-part-{}", unique()));
        let result = std::fs::File::create(&part)
            .and_then(|mut dst| copy(&mut src, &mut dst, stamp.size, progress))
            .and_then(|()| std::fs::rename(&part, local));
        if let Err(e) = result {
            let _ = std::fs::remove_file(&part);
            return Err(failed("download", e));
        }
        Ok(stamp)
    }

    pub fn mkdir(&self, path: &str) -> Result<(), OpError> {
        self.sftp.mkdir(Path::new(path), 0o755).map_err(|e| failed("new folder", e))
    }

    pub fn rename(&self, from: &str, to: &str) -> Result<(), OpError> {
        // Checked here too, for hosts that still run a build which overwrites.
        if from.to_lowercase() != to.to_lowercase() && self.lstat(to)?.is_some() {
            return Err(OpError::Failed(format!("rename: {to} already exists")));
        }
        self.sftp
            .rename(Path::new(from), Path::new(to), Some(RenameFlags::empty()))
            .map_err(|e| failed("rename", e))
    }

    pub fn delete(&self, path: &str, is_dir: bool) -> Result<(), OpError> {
        let p = Path::new(path);
        if is_dir { self.sftp.rmdir(p) } else { self.sftp.unlink(p) }
            .map_err(|e| failed("delete", e))
    }
}
