// Package gateway runs a local SSH server that exposes only the "sftp"
// subsystem. Each SFTP session is piped, byte for byte, into a stream opened
// to the remote host, so stock SFTP clients such as Cyberduck can browse and
// edit remote files without knowing anything about WebRTC.
package gateway

import (
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"

	"golang.org/x/crypto/ssh"

	"wftp/internal/pipe"
)

// Opener opens an authenticated stream to the remote host.
type Opener func(ctx context.Context) (io.ReadWriteCloser, error)

// Config configures the gateway.
type Config struct {
	// Listen is the local TCP address, e.g. 127.0.0.1:2222.
	Listen string
	// Password is required from the local SFTP client (any username).
	Password string
	// HostKeyPath persists the gateway's SSH host key ("" = ephemeral).
	HostKeyPath string
	// Open creates a stream to the remote host for each SFTP session.
	Open Opener
	// OpenPort, if set, serves "ssh -L" style forwarding to the host's ports.
	OpenPort func(ctx context.Context, port int) (io.ReadWriteCloser, error)
	Logger   *slog.Logger
}

// Gateway is a running local SFTP-over-SSH listener.
type Gateway struct {
	cfg Config
	ssh *ssh.ServerConfig
	ln  net.Listener
	log *slog.Logger
}

// Listen binds the listener and prepares the SSH configuration.
func Listen(cfg Config) (*Gateway, error) {
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	signer, err := loadOrCreateHostKey(cfg.HostKeyPath)
	if err != nil {
		return nil, err
	}
	want := []byte(cfg.Password)
	sc := &ssh.ServerConfig{
		PasswordCallback: func(_ ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			if subtle.ConstantTimeCompare(pw, want) == 1 {
				return nil, nil
			}
			return nil, errors.New("invalid password")
		},
	}
	sc.AddHostKey(signer)
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return nil, err
	}
	return &Gateway{cfg: cfg, ssh: sc, ln: ln, log: log}, nil
}

// Addr is the bound address.
func (g *Gateway) Addr() net.Addr { return g.ln.Addr() }

// Serve accepts connections until ctx is cancelled.
func (g *Gateway) Serve(ctx context.Context) error {
	go func() {
		<-ctx.Done()
		_ = g.ln.Close()
	}()
	for {
		c, err := g.ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go g.handleConn(ctx, c)
	}
}

func (g *Gateway) handleConn(ctx context.Context, nc net.Conn) {
	defer nc.Close()
	conn, chans, reqs, err := ssh.NewServerConn(nc, g.ssh)
	if err != nil {
		g.log.Debug("ssh handshake failed", "err", err)
		return
	}
	defer conn.Close()
	go ssh.DiscardRequests(reqs)

	for nch := range chans {
		if nch.ChannelType() == "direct-tcpip" && g.cfg.OpenPort != nil {
			go g.handleForward(ctx, nch)
			continue
		}
		if nch.ChannelType() != "session" {
			_ = nch.Reject(ssh.UnknownChannelType, "only session channels are supported")
			continue
		}
		ch, requests, err := nch.Accept()
		if err != nil {
			return
		}
		go g.handleSession(ctx, ch, requests)
	}
}

func (g *Gateway) handleForward(ctx context.Context, nch ssh.NewChannel) {
	var to struct {
		Host       string
		Port       uint32
		OriginHost string
		OriginPort uint32
	}
	if err := ssh.Unmarshal(nch.ExtraData(), &to); err != nil || to.Port == 0 || to.Port > 65535 ||
		(to.Host != "127.0.0.1" && to.Host != "localhost") {
		_ = nch.Reject(ssh.Prohibited, "only ports of the host itself (127.0.0.1) can be reached")
		return
	}
	stream, err := g.cfg.OpenPort(ctx, int(to.Port))
	if err != nil {
		g.log.Warn("forward port", "port", to.Port, "err", err)
		_ = nch.Reject(ssh.ConnectionFailed, err.Error())
		return
	}
	ch, reqs, err := nch.Accept()
	if err != nil {
		_ = stream.Close()
		return
	}
	go ssh.DiscardRequests(reqs)
	pipe.Both(ch, stream)
}

func (g *Gateway) handleSession(ctx context.Context, ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer ch.Close()
	for req := range reqs {
		ok := req.Type == "subsystem" && len(req.Payload) >= 4 && string(req.Payload[4:]) == "sftp"
		_ = req.Reply(ok, nil)
		if !ok {
			continue
		}
		// The SFTP stream owns the rest of this channel's life.
		go func() {
			for range reqs { // drain further requests
			}
		}()
		g.pipe(ctx, ch)
		return
	}
}

func (g *Gateway) pipe(ctx context.Context, ch ssh.Channel) {
	stream, err := g.cfg.Open(ctx)
	if err != nil {
		g.log.Warn("open remote stream", "err", err)
		return
	}
	defer stream.Close()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(stream, ch)
		_ = stream.Close() // client finished: tell the host
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(ch, stream)
		_ = ch.Close() // host finished: tell the client
	}()
	wg.Wait()
}
