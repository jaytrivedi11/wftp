# wftp: SFTP over WebRTC

Share a folder from your computer and open it from anywhere, without opening any
ports on that computer. Files travel over an encrypted WebRTC connection,
directly between the two machines when the networks allow it.

```
SFTP app ──SFTP──▶ wftp client ══ WebRTC data channel ══▶ wftp host ──▶ shared folder
                        ╲                                   ╱
                         ╲──── wftp signaling server ──────╱
                              (introduces the two sides)
```

## Features

- **No port forwarding.** The host only makes outgoing connections.
- **Use any SFTP app** (Cyberduck, `sftp`, ...) or the included desktop app.
- **Simple device adding.** A new device shows a code that changes every
  60 seconds. You type it on the host. Only the host can add a device.
- **Per-device control.** Optional expiry time and password for each device,
  and you can remove a device at any time.
- **New encryption keys for every connection**, kept only in memory.
- **Remote desktop and port forwarding** (Linux hosts), off unless you allow it.
- **Read-only mode**, and access is confined to the folder you share.
- **Your own server.** You run the signaling server, and optionally a TURN relay.
- **Desktop app:** browse, search, upload, download, rename, delete, preview
  files, edit them in your own editor with automatic upload, or edit in the app.

## The three parts

| Part             | Runs on                        | Command                              |
|------------------|--------------------------------|--------------------------------------|
| Host             | the computer with the files    | `wftp ...`                           |
| Client           | the computer you connect from  | `wftp client ...` or the desktop app |
| Signaling server | a machine both sides can reach | `wftp server ...`                    |

The signaling server only helps the two sides find each other. File data never
passes through it.

## Requirements

- [Go](https://go.dev/dl/) 1.26 or newer
- For the desktop app only: [Rust](https://rustup.rs) 1.85 or newer and the
  [Tauri system dependencies](https://tauri.app/start/prerequisites/)

wftp is developed on macOS. The Go programs also compile for Linux and Windows,
but have had less use there. The desktop app has only been built on macOS.

## Install

```sh
git clone https://github.com/jaytrivedi11/wftp.git
cd wftp
make install     # installs `wftp` to $(go env GOPATH)/bin
```

Add `$(go env GOPATH)/bin` to your `PATH` if `wftp` is not found.

## Try it on one computer

By default, everything uses a signaling server on your own machine
(`ws://127.0.0.1:8070`), so you can try it without setting up anything else.

```sh
wftp server start                 # 1. signaling server
mkdir -p ~/wftp-share
wftp start ~/wftp-share           # 2. share a folder
wftp client add                   # 3. shows a code; leave it open
```

In a second terminal:

```sh
wftp add XXXX-XXXX                # 4. the code from step 3
wftp client start                 # 5. local SFTP server on 127.0.0.1:2222
wftp client password              # 6. the password for your SFTP app
sftp -P 2222 wftp@127.0.0.1       # 7. any username works
```

Stop everything with `wftp client stop`, `wftp stop` and `wftp server stop`.

## Use it between two computers

The signaling server must be reachable by both. A small Linux VPS works well.
Below, `SERVER` is its address.

### 1. Signaling server

The quickest way, on any machine with wftp installed:

```sh
wftp server start --port 8070
```

To run it as a service on a Linux (x86-64) VPS:

```sh
make signal-linux
scp bin/linux/wftp-signal deploy/wftp-signal.service root@SERVER:/tmp/
ssh root@SERVER '
  install -m 755 /tmp/wftp-signal /usr/local/bin/wftp-signal &&
  install -m 644 /tmp/wftp-signal.service /etc/systemd/system/ &&
  systemctl daemon-reload && systemctl enable --now wftp-signal'
curl http://SERVER:8070/healthz          # -> ok
```

Open port 8070/tcp in the server's firewall.

**Restrict who can use your server** (recommended if it is on the internet): set
`REGISTRATION_TOKEN` in `/etc/wftp/signal.env` (see
[deploy/signal.env.example](deploy/signal.env.example)), then
`systemctl restart wftp-signal`. A new host needs the token once:
`wftp start --registration-token <token>`.

**Use TLS** for real use: put the server behind a reverse proxy that provides
HTTPS, and use a `wss://` address.

### 2. Host (the computer with the files)

```sh
wftp stop                                        # only if it is already running
wftp start --signal ws://SERVER:8070 ~/Documents
wftp status
```

The address is saved, so later `wftp start` is enough.

### 3. Client (the computer you connect from)

Desktop app: click **Add host**, enter `ws://SERVER:8070`, and a code appears.

Terminal:

```sh
wftp client add --signal ws://SERVER:8070
```

Then, **on the host**, type the code:

```sh
wftp add KF7Q-M2XD                              # no time limit, no password
wftp add KF7Q-M2XD --expires 7d --password      # both are optional
```

### 4. TURN relay (recommended)

Some networks cannot connect directly. A TURN relay covers that case; relayed
traffic uses your server's bandwidth. Copy `deploy/turnserver.conf.example` and
`deploy/signal.env.example` to the server, then run these there, in the folder
that holds them:

```sh
apt install coturn
install -m 640 -g turnserver turnserver.conf.example /etc/turnserver.conf
test -f /etc/wftp/signal.env || install -D -m 600 signal.env.example /etc/wftp/signal.env
$EDITOR /etc/turnserver.conf /etc/wftp/signal.env   # same secret in both, plus the server IP
ufw allow 3478 && ufw allow 49160:49660/udp
systemctl enable --now coturn && systemctl restart coturn wftp-signal
```

On some Debian/Ubuntu releases, also set `TURNSERVER_ENABLED=1` in
`/etc/default/coturn`. Test the relay with `wftp client start --relay-only`.

## Desktop app

```sh
make build desktop
./desktop/src-tauri/target/release/wftp-desktop
```

1. Click **Add host** and type the shown code on the host.
2. Double-click the host to connect. Right-click it to edit or remove it, or to
   see its log, or to open its screen with **Remote desktop** (Linux hosts).
3. Double-click a folder to open it, or a file to edit it. Saving in your editor
   uploads the change.

Preview uses Quick Look on macOS, and the default app elsewhere. The app asks
before replacing a file, including one that changed on the host since you opened
it.

## Remote desktop and port forwarding (Linux hosts)

A device can reach nothing but the shared folder until you list the ports it may
use. On the host:

```sh
wftp access laptop --ports 5900        # 5900 = remote desktop (VNC)
wftp access laptop --ports 22,5900     # also SSH
wftp access laptop --ports none        # take it back
```

**Remote desktop:** run a VNC server on the host, listening only on the host
itself. For an X11 session:

```sh
x11vnc -display :0 -localhost -rfbport 5900 -forever -shared -rfbauth ~/.vnc/passwd
```

Create the password first with `x11vnc -storepasswd`. Then, in the desktop app,
right-click the host and choose **Remote desktop**. The viewer is
[noVNC](https://github.com/novnc/noVNC).

**Any other port:**

```sh
wftp client forward 22 --local 2200    # then: ssh -X -p 2200 user@127.0.0.1
```

Only ports of the host itself can be reached, not other machines on its network.
Allowing remote desktop or SSH lets that device **control the computer**, not
just the shared folder. Removing the permission closes open connections.

### Try it without a Linux computer

[deploy/linux-test/run.sh](deploy/linux-test/run.sh) starts a Linux host with an
Xfce desktop in Docker. With a signaling server running (`wftp server start`):

```sh
deploy/linux-test/run.sh ws://YOUR_COMPUTER_ADDRESS:8070
```

Use your computer's network address, not `127.0.0.1`, so that the container can
reach it. Then:

1. In the desktop app, click **Add host** and enter the same address.
2. Allow the code it shows:
   `docker exec -it wftp-linux wftp add CODE --ports 5900`
3. Right-click the new host and choose **Remote desktop**.

Remove the test host with `docker rm -f wftp-linux`. Its VNC server has no
password and only accepts connections from inside the container; do not copy
that setting to a shared computer.

## Commands

The host, client and server share the same basic commands:

| Host | Client | Signaling server |
|---|---|---|
| `wftp start` | `wftp client start [--port N]` | `wftp server start [--port N]` |
| `wftp stop` | `wftp client stop` | `wftp server stop` |
| `wftp status` | `wftp client status` | `wftp server status` |
| `wftp logs` | `wftp client logs` | `wftp server logs` |
| `wftp config set KEY VALUE` | `wftp client config set KEY VALUE` | `wftp server config set KEY VALUE` |
| `wftp edit` | `wftp client edit` | `wftp server edit` |

Managing devices (host only):

```sh
wftp devices                      # who can connect
wftp access laptop --expires 1h   # change expiry or password
wftp remove laptop                # take access away
```

Removal and expiry also end running sessions. Run `wftp <command> -h` for
options.

`wftp start` does not start again after a reboot. For that, run
`wftp start --foreground` from a service manager.

## Settings files

Everything is stored in `~/.config/wftp/` (`%AppData%\wftp` on Windows). These
files can contain secrets: do not share or commit them.

| File | Used by |
|---|---|
| `host.toml`, `host.devices.json` | host settings and the list of devices |
| `client.toml` | command-line client |
| `hosts.toml` | desktop app |
| `server.toml` | `wftp server` |

## Security

- Each device gets its own random secret when the host adds it. It is sent
  through a password-authenticated key exchange
  ([schollz/pake](https://github.com/schollz/pake)) keyed by the code, so the
  signaling server cannot read or replace it. A wrong guess uses the code up.
- Only add codes you can see on your own screen or were given directly.
- Each connection has its own key pair, and encryption keys are agreed with
  ECDHE.
- Every stream does a mutual HMAC handshake bound to that connection's
  certificates. A device password is part of the handshake and is not stored on
  the client. Five wrong attempts lock the device for a minute.
- `ws://` is not encrypted: host IDs, connection metadata and signaling tokens
  are visible on the network. The tokens cannot read files, but can take over a
  host ID. Use `wss://`.
- By default, a public STUN server from Google is used to discover network
  addresses, unless your signaling server or settings provide one.
- Share the smallest folder you need. Symlinks are not supported and cannot lead
  outside the shared folder.

This project has **not had an independent security audit**.

## Known limitations

- The desktop app runs one file operation at a time, and a running transfer
  cannot be cancelled.
- Symlinks are not supported.
- Remote desktop and port forwarding need a Linux host. They are new, and have
  only been tried with a macOS client and the Docker test host.
- Remote desktop has no sound and does not share the clipboard.

## Development

```sh
make test            # Go tests
make vet
make desktop-test    # desktop end-to-end test
```

```
cmd/wftp          the wftp command (host, client, server)
cmd/wftp-signal   stand-alone signaling server
internal/         signaling, WebRTC, authentication, SFTP, settings, tests
desktop/          Tauri app: ui/ (HTML, CSS, JS, noVNC) and src-tauri/ (Rust)
deploy/           systemd unit, example server settings, Linux test host
```

Bug reports and pull requests are welcome.

## License

[MIT](LICENSE) © 2026 Jay Trivedi

The included copy of noVNC in `desktop/ui/novnc/` is under the
[MPL 2.0](desktop/ui/novnc/LICENSE.txt).
