# wftp — SFTP over WebRTC

Share a folder from any machine and reach it from any SFTP GUI (Cyberduck,
etc.) with a direct peer-to-peer WebRTC link — no open ports on the host.

```
Cyberduck ──SFTP/SSH──▶ wftp (local gateway) ══WebRTC data channel══▶ wftpd (host) ──▶ shared folder
                                   ╲                                   ╱
                                    ╲── signaling (offer/answer/ICE) ──╱
                                            wftp-signal server
```

| Binary        | Role                                                                 |
|---------------|----------------------------------------------------------------------|
| `wftp-signal` | Signaling server (WebSocket). Relays SDP/ICE only, never file data.  |
| `wftpd`       | Host agent. Registers an ID, serves a directory as SFTP over WebRTC. |
| `wftp`        | Client. Local SSH/SFTP gateway that tunnels into the host.           |
| `desktop/`    | Tauri desktop app: file browser + editor; drives the `wftp` gateway. |

## Setup (once)

**1. Signaling server on your VPS (SERVER)**
```sh
make signal-linux                                  # builds bin/linux/wftp-signal
scp bin/linux/wftp-signal deploy/wftp-signal.service root@SERVER:/tmp/
ssh root@SERVER '
  install -m 755 /tmp/wftp-signal /usr/local/bin/wftp-signal &&
  install -m 644 /tmp/wftp-signal.service /etc/systemd/system/ &&
  systemctl daemon-reload && systemctl enable --now wftp-signal &&
  (ufw allow 8070/tcp || true)'
curl http://SERVER:8070/healthz            # -> ok
```

**Who may register hosts** — put a `REGISTRATION_TOKEN` in
`/etc/wftp/signal.env` (see `deploy/signal.env.example`), then
`systemctl restart wftp-signal`. A new host needs it once:
`wftpd -init -registration-token <token>`, or `registration_token` in an
existing `host.toml`.

**TURN relay (recommended)** — needed when the two networks cannot connect
directly. Run these on the server, from copies of the files in `deploy/`:
```sh
apt install coturn
install -m 640 -g turnserver turnserver.conf.example /etc/turnserver.conf
test -f /etc/wftp/signal.env || install -D -m 600 signal.env.example /etc/wftp/signal.env
$EDITOR /etc/turnserver.conf /etc/wftp/signal.env   # same secret in both, plus the server IP
ufw allow 3478 && ufw allow 49160:49660/udp
systemctl enable --now coturn && systemctl restart coturn wftp-signal
```
On some Debian/Ubuntu releases, also set `TURNSERVER_ENABLED=1` in
`/etc/default/coturn`.

`wftp-signal` hands hosts and clients one-hour TURN credentials; the TURN secret
stays on the server. To check the relay, run `./bin/wftp -relay-only` and
connect with an SFTP client. Relayed file traffic uses the server's bandwidth.

**2. Host machine** (the one whose files you want to reach)
```sh
make build
./bin/wftpd -init -root ~/Documents   # writes ~/.config/wftp/host.toml, prints a pairing code
./bin/wftpd                           # from now on, just this
```
Run `./bin/wftpd -pair` to print the code again for another device. The code
contains the secret, so treat it like a password. `-name` sets the label shown
in the app.

**3. Client machine**

In the desktop app (below), click **Add host** and paste the pairing code.
Repeat for every machine you want in the list.

For Cyberduck and other SFTP clients, use the command line instead:
```sh
./bin/wftp -init -secret <secret-from-step-2> -host <id-from-step-2>
./bin/wftp               # local SFTP gateway on 127.0.0.1:2222 (for Cyberduck etc.)
```
The desktop app:

```sh
make build desktop       # builds desktop/src-tauri/target/release/wftp-desktop
./desktop/src-tauri/target/release/wftp-desktop
```
Hosts are saved to `~/.config/wftp/hosts.toml` (an existing `client.toml` is
imported on first run). Select a host and click **Connect**, or double-click it. Click anywhere on a row to select it; double-click a folder
to enter it, or a file to open it in your editor (Settings > External editor,
empty = system default). Saving in the editor uploads the change automatically.
**Quick edit** edits inside the app instead. The app starts its own `wftp`
gateway on a free port and stops it on disconnect.

Saves and uploads go to a temporary file that is swapped in when complete. The
app asks before replacing a file, including one that changed on the host since
you opened it. External edit copies are kept in `~/.config/wftp/edits/` while
they hold changes that have not been uploaded.

Flags on any binary override the config file (`-signal`, `-host`, `-id`,
`-root`, `-read-only`, `-stun`, `-config`, `-v`).

## Layout

```
cmd/            entry points (one main per binary)
internal/
  signaling/    message types, hub server, client
  peer/         pion/webrtc wrapper: Host, Client, data-channel streams
  auth/         mutual HMAC shared-secret handshake (runs on every stream)
  fsserver/     SFTP file server confined to a root dir (os.Root)
  gateway/      local SSH server exposing only the sftp subsystem
  agent/        host-side wiring (peer + auth + fsserver)
  config/       host.toml / client.toml loading and templates
  e2e/          full-stack tests
desktop/         Tauri app: ui/ (HTML, CSS, JS) and src-tauri/ (Rust backend)
deploy/          systemd unit for the signaling server
```

## Security notes (v1)

- Data channels are DTLS-encrypted, and every stream does a mutual HMAC
  handshake that is bound to the certificates of that connection. A signaling
  server (or anyone tampering with signaling) that puts itself in the middle
  fails the handshake. It can still block connections.
- The secret is the only protection: use the random one `wftpd -init` makes. A
  short one could be guessed offline by someone in the middle.
- A handshake must finish within 10 s, a new connection must authenticate
  within 30 s, and unauthenticated connections and data channels are capped.
  Only holders of the secret (and the signaling server) can reach a host to use
  those slots.
- `ws://` is unencrypted: the secret is never sent, but host IDs and SDP/ICE
  metadata (including IP addresses) are visible. Use `wss://` in production.
- Signaling is authenticated. A host owns its ID through `signal_key` (next to
  `host.toml`); the first registration claims it. Clients present a token
  derived from the shared secret and can only talk to that host. Set
  `REGISTRATION_TOKEN` to control who may claim new IDs.
- These tokens are sent as they are, so over `ws://` someone watching the
  network can copy them. They cannot read files with them (that needs the
  secret), but could take over a host ID. Use `wss://`.
- A host that loses `signal_key` cannot reclaim its ID: remove the entry from
  `/var/lib/wftp-signal/hosts.json` and restart the server, or use a new ID.
- Hosts and clients must run the same handshake version: update them together.
- Symlinks are unsupported and cannot escape the shared root.
- TURN credentials go only to authenticated peers. Without
  `REGISTRATION_TOKEN` anyone can become one by registering a host, so set
  limits in `turnserver.conf` too.
