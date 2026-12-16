// Package peer wraps pion/webrtc to give the rest of the program plain
// io.ReadWriteCloser streams backed by WebRTC data channels.
package peer

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"strings"
	"sync"

	"github.com/pion/webrtc/v4"

	"wftp/internal/signaling"
)

// DefaultSTUN is the usual FallbackSTUN.
var DefaultSTUN = []string{"stun:stun.l.google.com:19302"}

// Config holds settings shared by Host and Client.
type Config struct {
	// SignalURL is the signaling server base URL, e.g. ws://localhost:8070.
	SignalURL string
	// ICEServers are STUN URLs chosen by the user. Servers offered by the
	// signaling server (including TURN) are used in addition.
	ICEServers []string
	// FallbackSTUN is used when neither of those provides anything. With all
	// three empty, only host candidates are gathered.
	FallbackSTUN []string
	// RelayOnly forces traffic through TURN, to check that it works.
	RelayOnly bool
	// AccessToken (signaling.AccessToken of the shared secret) lets clients
	// reach a host through signaling. Hosts and clients both set it.
	AccessToken string
	// AccessTokens, when set, replaces AccessToken for a host: one token per
	// device, separated by commas. Signal Reload after it changes.
	AccessTokens func() string
	Reload       <-chan struct{}
	// HostKey proves a host owns its ID. Empty uses a temporary key, so the
	// ID cannot be reclaimed after a restart.
	HostKey string
	// RegistrationToken is for claiming a new ID on a restricted server.
	RegistrationToken string
	// OnStatus, when set, is told when a host registers with the signaling
	// server or loses it.
	OnStatus func(online bool, err error)
	// Logger is optional.
	Logger *slog.Logger
}

func (c Config) logger() *slog.Logger {
	if c.Logger != nil {
		return c.Logger
	}
	return slog.Default()
}

// offeredICE asks the signaling server for ICE servers. Failure is not fatal:
// a direct connection may well work without them.
func (c Config) offeredICE(ctx context.Context, id string, auth signaling.Auth) []signaling.ICEServer {
	servers, err := signaling.FetchICE(ctx, c.SignalURL, id, auth)
	if err != nil {
		c.logger().Warn("continuing without TURN", "err", err)
	}
	return servers
}

func clean(urls []string) []string {
	var out []string
	for _, u := range urls {
		if u = strings.TrimSpace(u); u != "" {
			out = append(out, u)
		}
	}
	return out
}

func (c Config) rtcConfig(offered []signaling.ICEServer) webrtc.Configuration {
	var cfg webrtc.Configuration
	if urls := clean(c.ICEServers); len(urls) > 0 {
		cfg.ICEServers = append(cfg.ICEServers, webrtc.ICEServer{URLs: urls})
	}
	for _, s := range offered {
		ice := webrtc.ICEServer{URLs: s.URLs}
		if s.Username != "" {
			ice.Username, ice.Credential = s.Username, s.Credential
		}
		cfg.ICEServers = append(cfg.ICEServers, ice)
	}
	if urls := clean(c.FallbackSTUN); len(cfg.ICEServers) == 0 && len(urls) > 0 {
		cfg.ICEServers = []webrtc.ICEServer{{URLs: urls}}
	}
	if c.RelayOnly {
		cfg.ICETransportPolicy = webrtc.ICETransportPolicyRelay
	}
	return cfg
}

// newAPI builds a pion API with data channel detaching enabled so streams can
// be used through plain Read/Write.
func newAPI() *webrtc.API {
	se := webrtc.SettingEngine{}
	se.DetachDataChannels()
	return webrtc.NewAPI(webrtc.WithSettingEngine(se))
}

func randomID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// trickle buffers local ICE candidates until the SDP they belong to has been
// sent, because the remote side cannot accept candidates before it has the
// description.
type trickle struct {
	mu    sync.Mutex
	ready bool
	queue []webrtc.ICECandidateInit
	send  func(webrtc.ICECandidateInit)
}

func newTrickle(send func(webrtc.ICECandidateInit)) *trickle {
	return &trickle{send: send}
}

func (t *trickle) add(c webrtc.ICECandidateInit) {
	t.mu.Lock()
	if !t.ready {
		t.queue = append(t.queue, c)
		t.mu.Unlock()
		return
	}
	t.mu.Unlock()
	t.send(c)
}

func (t *trickle) open() {
	t.mu.Lock()
	t.ready = true
	q := t.queue
	t.queue = nil
	t.mu.Unlock()
	for _, c := range q {
		t.send(c)
	}
}
