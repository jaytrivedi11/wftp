//! End to end against the real `wftp-signal` and `wftp` programs.
//! Run `make build` first, then: cargo test -- --ignored

use crate::edits::{EditEvent, Edits};
use crate::session::{self, Expect, OpError};
use std::path::Path;
use std::process::{Child, Command, Stdio};
use std::sync::Arc;
use std::time::Duration;

struct Proc(Child);
impl Drop for Proc {
    fn drop(&mut self) {
        let _ = self.0.kill();
        let _ = self.0.wait();
    }
}

fn start(bin: &Path, args: &[&str]) -> Proc {
    Proc(Command::new(bin).args(args).stdout(Stdio::null()).stderr(Stdio::null()).spawn().expect("run `make build` first"))
}

fn wait_until(mut ready: impl FnMut() -> bool) {
    for _ in 0..50 {
        if ready() {
            return;
        }
        std::thread::sleep(Duration::from_millis(200));
    }
    panic!("timed out");
}

fn settle() {
    std::thread::sleep(Duration::from_millis(800));
}

#[test]
#[ignore]
fn end_to_end() {
    let bin = Path::new(env!("CARGO_MANIFEST_DIR")).join("../../bin");
    let tmp = std::env::temp_dir().join(format!("wftp-desktop-test-{}", std::process::id()));
    let share = tmp.join("share");
    std::fs::create_dir_all(&share).unwrap();
    // Keep the gateway's host key out of the real config folder.
    // SAFETY: this is the only test that runs with --ignored.
    unsafe { std::env::set_var("XDG_CONFIG_HOME", tmp.join("config")) };

    let port = std::net::TcpListener::bind("127.0.0.1:0").unwrap().local_addr().unwrap().port();
    let signal_addr = format!("127.0.0.1:{port}");
    let signal_url = format!("ws://{signal_addr}");
    let _signal = start(&bin.join("wftp-signal"), &["-addr", &signal_addr]);
    wait_until(|| std::net::TcpStream::connect(&signal_addr).is_ok());

    // Set the host up the way a user does.
    let host_config = tmp.join("host.toml");
    let host_config = host_config.to_str().unwrap();
    let init = Command::new(bin.join("wftp"))
        .args(["init", "-config", host_config, "-signal", &signal_url])
        .arg(share.to_str().unwrap())
        .output()
        .unwrap();
    assert!(init.status.success());
    let host = start(&bin.join("wftp"), &["start", "--foreground", "-config", host_config]);

    // Add this device: it shows a code, and the owner of the host types it in.
    // SAFETY: as above.
    unsafe { std::env::set_var("WFTP_BIN", bin.join("wftp")) };
    let mut adding = None;
    let cfg = session::add_device(
        &signal_url,
        |child| adding = Some(Proc(child)),
        |code, _| {
            let wftp = bin.join("wftp");
            let config = host_config.to_string();
            std::thread::spawn(move || {
                std::thread::sleep(Duration::from_millis(500));
                let added = Command::new(wftp).args(["add", &code, "-config", &config, "-name", "Test box"]).status().unwrap();
                assert!(added.success());
            });
        },
    )
    .unwrap();
    assert_eq!(cfg.signal, signal_url);
    assert!(!cfg.password_required && !cfg.device.is_empty());

    // The host needs a moment to register with the signaling server.
    let mut conn = None;
    wait_until(|| {
        conn = session::connect(&cfg, "", Arc::new(|l| eprintln!("{l}"))).ok();
        conn.is_some()
    });
    let conn = conn.unwrap();
    let read = |name: &str| std::fs::read_to_string(share.join(name)).unwrap();
    let none = &mut |_, _| {};
    let write = |path: &str, body: &str, expect| {
        conn.write(path, &mut body.as_bytes(), body.len() as u64, expect, &mut |_, _| {})
    };
    let names = || conn.list("/").unwrap().into_iter().map(|e| e.name).collect::<Vec<_>>();

    // create, then refuse to overwrite without consent
    write("/a.txt", "one", Expect::Absent).unwrap();
    assert!(matches!(write("/a.txt", "two", Expect::Absent), Err(OpError::Conflict(_))));
    assert_eq!(read("a.txt"), "one");

    // replacing leaves no temporary files behind
    write("/a.txt", "three", Expect::Any).unwrap();
    assert_eq!(read("a.txt"), "three");
    assert_eq!(names(), ["a.txt"]);

    // a change made on the host is detected
    let (_, stamp) = conn.read_text("/a.txt").unwrap();
    std::fs::write(share.join("a.txt"), "changed on host").unwrap();
    assert!(matches!(write("/a.txt", "mine", Expect::Unchanged(stamp)), Err(OpError::Conflict(_))));
    assert_eq!(read("a.txt"), "changed on host");

    // large transfer both ways
    let big = vec![7u8; 4 * 1024 * 1024];
    let local = tmp.join("big.bin");
    std::fs::write(&local, &big).unwrap();
    conn.upload(&local, "/big.bin", Expect::Absent, none).unwrap();
    let back = tmp.join("back.bin");
    conn.download("/big.bin", &back, none).unwrap();
    assert!(std::fs::read(&back).unwrap() == big);

    // a failed download must not damage the existing local file
    assert!(conn.download("/missing", &back, none).is_err());
    assert!(std::fs::read(&back).unwrap() == big);

    // folders and rename
    conn.mkdir("/d").unwrap();
    assert!(conn.rename("/a.txt", "/big.bin").is_err());
    conn.rename("/a.txt", "/d/a.txt").unwrap();
    conn.delete("/d/a.txt", false).unwrap();
    conn.delete("/d", true).unwrap();
    conn.delete("/big.bin", false).unwrap();

    // external editing: saves are uploaded, host changes raise a conflict
    write("/e.txt", "start", Expect::Absent).unwrap();
    let copy = tmp.join("edit").join("e.txt");
    std::fs::create_dir_all(copy.parent().unwrap()).unwrap();
    let base = conn.download("/e.txt", &copy, none).unwrap();
    let mut edits = Edits::default();
    edits.add(&conn.host, "/e.txt", copy.clone(), base);
    assert!(edits.unsynced().is_empty());

    std::fs::write(&copy, "saved in editor").unwrap();
    assert!(edits.tick(&conn).is_empty()); // waits for the file to settle
    settle();
    assert!(matches!(edits.tick(&conn)[..], [EditEvent::Uploaded { .. }]));
    assert_eq!(read("e.txt"), "saved in editor");

    // opening it again keeps the path, so an earlier editor window still works
    let root = tmp.join("edit");
    let open = |edits: &mut Edits| {
        edits.open(&conn, "/e.txt", "e.txt".as_ref(), &root, &mut |_, _| {}).unwrap()
    };
    std::fs::write(share.join("e.txt"), "newer on host").unwrap();
    assert_eq!(open(&mut edits), copy);
    assert_eq!(std::fs::read_to_string(&copy).unwrap(), "newer on host");
    assert!(edits.unsynced().is_empty());
    std::fs::write(&copy, "saved from the first window").unwrap();
    assert_eq!(open(&mut edits), copy, "unsent changes are not downloaded over");
    edits.tick(&conn);
    settle();
    assert!(matches!(edits.tick(&conn)[..], [EditEvent::Uploaded { .. }]));
    assert_eq!(read("e.txt"), "saved from the first window");

    std::fs::write(share.join("e.txt"), "someone else's change").unwrap();
    std::fs::write(&copy, "my second save").unwrap();
    edits.tick(&conn);
    settle();
    assert!(matches!(edits.tick(&conn)[..], [EditEvent::Conflict { .. }]));
    assert_eq!(read("e.txt"), "someone else's change");
    edits.clean_up();
    assert!(copy.exists(), "unsent changes must be kept");
    // an answer that cannot be carried out leads to asking again
    assert!(edits.resolve(None, &conn.host, "/e.txt", true).is_err());
    std::fs::remove_file(share.join("e.txt")).unwrap();
    std::fs::create_dir(share.join("e.txt")).unwrap();
    assert!(edits.resolve(Some(&conn), &conn.host, "/e.txt", true).is_err());
    std::fs::remove_dir(share.join("e.txt")).unwrap();
    std::fs::write(share.join("e.txt"), "someone else's change").unwrap();
    std::thread::sleep(Duration::from_millis(5200));
    assert!(matches!(edits.tick(&conn)[..], [EditEvent::Conflict { .. }]));
    edits.resolve(Some(&conn), &conn.host, "/e.txt", true).unwrap();
    assert_eq!(read("e.txt"), "my second save");

    // losing the host is noticed, and unsent changes survive
    drop(host);
    std::fs::write(&copy, "saved while offline").unwrap();
    edits.tick(&conn);
    settle();
    assert!(matches!(edits.tick(&conn)[..], [EditEvent::Failed { .. }]));
    assert!(!conn.alive());
    edits.clean_up();
    assert!(copy.exists());

    drop(conn);
    let _ = std::fs::remove_dir_all(tmp);
}
