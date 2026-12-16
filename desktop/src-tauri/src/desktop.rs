//! Carries the remote screen (VNC) between the host and the viewer in the app.
//! It goes through the local gateway like `ssh -L`, so no further port is
//! opened on this computer.

use ssh2::Session;
use std::io::{Read, Write};
use std::net::{SocketAddr, TcpStream};
use std::sync::mpsc::{Receiver, Sender, TryRecvError, channel};
use std::time::Duration;

/// Where the VNC server on the host listens.
pub const VNC_PORT: u16 = 5900;

/// Opens the host's port and relays it until the returned sender is dropped or
/// the other side closes. `on_data` gets what arrives, then an empty slice once.
pub fn open(
    gateway: SocketAddr,
    secret: &str,
    port: u16,
    mut on_data: impl FnMut(&[u8]) + Send + 'static,
) -> Result<Sender<Vec<u8>>, String> {
    let tcp = TcpStream::connect_timeout(&gateway, Duration::from_secs(5))
        .map_err(|e| format!("connect gateway: {e}"))?;
    let mut session = Session::new().map_err(|e| e.to_string())?;
    session.set_tcp_stream(tcp);
    session.set_timeout(30_000);
    session.handshake().map_err(|e| format!("ssh handshake: {e}"))?;
    session.userauth_password("wftp", secret).map_err(|e| format!("gateway login: {e}"))?;
    let mut remote = session.channel_direct_tcpip("127.0.0.1", port, None).map_err(|e| {
        format!(
            "the host refused. It must be Linux, this device needs 'wftp access NAME --ports {port}' there, \
             and a VNC server must be running on port {port} ({e})"
        )
    })?;
    session.set_blocking(false);

    let (tx, rx): (Sender<Vec<u8>>, Receiver<Vec<u8>>) = channel();
    std::thread::spawn(move || {
        let _session = session;
        let mut buf = vec![0; 64 * 1024];
        let mut out: Vec<u8> = Vec::new();
        'relay: loop {
            let mut idle = true;
            match remote.read(&mut buf) {
                Ok(0) => break,
                Ok(n) => {
                    on_data(&buf[..n]);
                    idle = false;
                }
                Err(e) if e.kind() == std::io::ErrorKind::WouldBlock => {}
                Err(_) => break,
            }
            loop {
                match rx.try_recv() {
                    Ok(data) => out.extend_from_slice(&data),
                    Err(TryRecvError::Empty) => break,
                    Err(TryRecvError::Disconnected) => break 'relay,
                }
            }
            if !out.is_empty() {
                match remote.write(&out) {
                    Ok(n) => {
                        out.drain(..n);
                        idle = false;
                    }
                    Err(e) if e.kind() == std::io::ErrorKind::WouldBlock => {}
                    Err(_) => break,
                }
            }
            if idle {
                std::thread::sleep(Duration::from_millis(3));
            }
        }
        on_data(&[]);
    });
    Ok(tx)
}
