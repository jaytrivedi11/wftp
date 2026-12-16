# wftp — SFTP over WebRTC

Share a folder from any machine and reach it from any SFTP GUI (Cyberduck,
etc.) with a direct peer-to-peer WebRTC link — no open ports on the host.

```
Cyberduck ──SFTP/SSH──▶ wftp (local gateway) ══WebRTC data channel══▶ wftp start (host) ──▶ shared folder
                                   ╲                                   ╱
                                    ╲── signaling (offer/answer/ICE) ──╱
                                            wftp-signal server
```

| Binary        | Role                                                                 |
|---------------|----------------------------------------------------------------------|
| `wftp-signal` | Signaling server (WebSocket). Relays SDP/ICE only, never file data.  |
| `wftp`        | Shares a folder (`wftp start`) or connects to one (`wftp connect`).  |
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
`wftp start --registration-token <token>`, or
`wftp config set registration_token <token>`.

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
stays on the server. To check the relay, run `wftp client start --relay-only` and
connect with an SFTP client. Relayed file traffic uses the server's bandwidth.

**2. Install `wftp`** on each machine (needs Go):
```sh
make install             # installs to $(go env GOPATH)/bin; add that to your PATH
```

**3. Share a folder** (on the machine whose files you want to reach)
```sh
wftp start ~/Documents   # first run sets up and prints a pairing code
wftp status
wftp stop
```

| Command | What it does |
|---|---|
| `wftp start [folder]` | Share a folder in the background. Without a folder: the saved one, or `~/wftp-share` on first run. |
| `wftp status` / `stop` / `restart` | Check, stop, or apply changed settings. |
| `wftp pair` | Print the pairing code again. It contains the secret, so treat it like a password. |
| `wftp config` | Show settings. |
| `wftp config set read_only true` | Change one setting. |
| `wftp edit` | Open the settings file in your editor. |
| `wftp logs` | Show the log. |

Settings are in `~/.config/wftp/host.toml`. `wftp start` does not start again
by itself after a reboot; for that, run `wftp start --foreground` from a
service manager.

**4. Connect**

In the desktop app (below), click **Add host** and paste the pairing code.
Repeat for every machine you want in the list.

For Cyberduck and other SFTP clients, use the command line instead:
```sh
wftp client setup        # paste the pairing code
wftp client start        # local SFTP server on 127.0.0.1:2222
wftp client password     # the password to type in your SFTP app
```

### The same commands for every part

| Host | Client | Signaling server |
|---|---|---|
| `wftp start` | `wftp client start [--port N]` | `wftp server start [--port N]` |
| `wftp stop` | `wftp client stop` | `wftp server stop` |
| `wftp status` | `wftp client status` | `wftp server status` |
| `wftp config set KEY VALUE` | `wftp client config set KEY VALUE` | `wftp server config set KEY VALUE` |
| `wftp edit` | `wftp client edit` | `wftp server edit` |

`restart` and `logs` work the same way. To run your own server, start it and
point the host at it:
```sh
wftp server start --port 9000
wftp config set signal ws://SERVER_ADDRESS:9000
wftp restart
```
Then pair your clients again, because the pairing code includes the server.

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

Run `wftp <command> -h` to see its options.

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

- Every connection uses its own key pair, made when it starts and kept only in
  memory on each side. Signaling carries the fingerprint of the public
  certificate; private keys are never sent or saved. Encryption keys are agreed
  with ECDHE, so recorded traffic cannot be decrypted later.
- Data channels are DTLS-encrypted, and every stream does a mutual HMAC
  handshake that is bound to the certificates of that connection. A signaling
  server (or anyone tampering with signaling) that puts itself in the middle
  fails the handshake. It can still block connections.
- The secret is the only protection: use the random one `wftp start` makes. A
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
