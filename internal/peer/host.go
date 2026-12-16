package peer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"

	"wftp/internal/signaling"
)

// StreamHandler is invoked once per authenticated data channel. It owns rwc
// and must close it when done.
type StreamHandler func(ctx context.Context, rwc io.ReadWriteCloser)

// Limits bounds what peers can make a Host hold. Anyone who knows the host ID
// can start a connection, so those without proof of the secret get little.
type Limits struct {
	// Pending is how many connections may be waiting to authenticate.
	Pending int
	// Sessions is how many connections may exist in total.
	Sessions int
	// PendingStreams and Streams bound the open data channels of a connection
	// before and after it has authenticated.
	PendingStreams, Streams int
	// AuthWindow is how long a new connection has to authenticate.
	AuthWindow time.Duration
}

// DefaultLimits suit a personal host.
var DefaultLimits = Limits{Pending: 16, Sessions: 64, PendingStreams: 8, Streams: 32, AuthWindow: 30 * time.Second}

// session is one client connection. Its fields are guarded by Host.mu.
type session struct {
	pc      *webrtc.PeerConnection
	trusted bool // a stream on it has authenticated
	failed  bool // a handshake failed before that; no more attempts
	streams int
	expiry  *time.Timer
}

// Host registers with the signaling server under an ID and accepts WebRTC
// connections from clients, handing every authenticated data channel to a
// StreamHandler.
type Host struct {
	// Limits may be changed before Run.
	Limits Limits

	auth    Authenticator
	cfg     Config
	id      string
	handler StreamHandler
	api     *webrtc.API

	mu       sync.Mutex
	sessions map[string]*session

	// reloading is set when the connection was closed to register again.
	reloading atomic.Bool

	// Used only by the signaling read loop.
	offered   []signaling.ICEServer
	offeredAt time.Time
}

// iceServers returns the offered servers, refreshed well before the TURN
// credentials expire.
func (h *Host) signalAuth() signaling.Auth {
	access := h.cfg.AccessToken
	if h.cfg.AccessTokens != nil {
		access = h.cfg.AccessTokens()
	}
	return signaling.Auth{HostKey: h.cfg.HostKey, AccessToken: access, RegistrationToken: h.cfg.RegistrationToken}
}

func (h *Host) iceServers(ctx context.Context) []signaling.ICEServer {
	if time.Since(h.offeredAt) > 10*time.Minute {
		h.offered, h.offeredAt = h.cfg.offeredICE(ctx, h.id, h.signalAuth()), time.Now()
	}
	return h.offered
}

// NewHost creates a Host that registers as id.
func NewHost(cfg Config, id string, auth Authenticator, handler StreamHandler) *Host {
	if cfg.HostKey == "" {
		cfg.HostKey = signaling.NewKey()
	}
	return &Host{
		Limits:   DefaultLimits,
		auth:     auth,
		cfg:      cfg,
		id:       id,
		handler:  handler,
		api:      newAPI(),
		sessions: make(map[string]*session),
	}
}

// Run keeps the host registered with the signaling server, reconnecting with
// backoff, until ctx is cancelled.
func (h *Host) Run(ctx context.Context) error {
	log := h.cfg.logger()
	backoff := time.Second
	for {
		start := time.Now()
		err := h.serve(ctx)
		if ctx.Err() != nil {
			h.closeAll()
			return ctx.Err()
		}
		if h.reloading.Swap(false) {
			continue // on purpose: no need to wait
		}
		if time.Since(start) > 30*time.Second {
			backoff = time.Second
		}
		log.Warn("signaling connection lost, retrying", "err", err, "in", backoff)
		if h.cfg.OnStatus != nil {
			h.cfg.OnStatus(false, err)
		}
		select {
		case <-ctx.Done():
			h.closeAll()
			return ctx.Err()
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func (h *Host) serve(ctx context.Context) error {
	log := h.cfg.logger()
	conn, err := signaling.Dial(ctx, h.cfg.SignalURL, h.id, h.signalAuth())
	if err != nil {
		return err
	}
	defer conn.Close()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
		case <-h.cfg.Reload: // register again with the new tokens
			h.reloading.Store(true)
		case <-done:
			return
		}
		_ = conn.Close()
	}()
	log.Info("registered with signaling server", "id", h.id)
	if h.cfg.OnStatus != nil {
		h.cfg.OnStatus(true, nil)
	}

	for {
		msg, err := conn.Receive()
		if err != nil {
			return err
		}
		switch msg.Type {
		case signaling.TypeOffer:
			if err := h.handleOffer(ctx, conn, msg); err != nil {
				log.Warn("offer failed", "from", msg.From, "err", err)
				// Tell the client now instead of letting it time out.
				text, _ := json.Marshal("host rejected connection: " + err.Error())
				_ = conn.Send(signaling.Message{Type: signaling.TypeError, To: msg.From, Session: msg.Session, Payload: text})
			}
		case signaling.TypeCandidate:
			h.handleCandidate(msg)
		case signaling.TypeError:
			log.Debug("signaling error", "session", msg.Session, "payload", string(msg.Payload))
		}
	}
}

func sessionKey(m signaling.Message) string { return m.From + "/" + m.Session }

func (h *Host) handleOffer(ctx context.Context, conn *signaling.Conn, msg signaling.Message) error {
	log := h.cfg.logger()
	var offer webrtc.SessionDescription
	if err := json.Unmarshal(msg.Payload, &offer); err != nil {
		return fmt.Errorf("bad offer: %w", err)
	}
	config, err := h.cfg.sessionConfig(h.iceServers(ctx))
	if err != nil {
		return err
	}
	pc, err := h.api.NewPeerConnection(config)
	if err != nil {
		return err
	}
	key := sessionKey(msg)
	sess, err := h.admit(key, pc)
	if err != nil {
		_ = pc.Close()
		return err
	}

	tr := newTrickle(func(c webrtc.ICECandidateInit) {
		payload, _ := json.Marshal(c)
		_ = conn.Send(signaling.Message{Type: signaling.TypeCandidate, To: msg.From, Session: msg.Session, Payload: payload})
	})
	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c != nil {
			tr.add(c.ToJSON())
		}
	})
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		log.Debug("peer connection state", "client", msg.From, "state", s.String())
		if s == webrtc.PeerConnectionStateFailed || s == webrtc.PeerConnectionStateClosed {
			h.drop(key, pc)
		}
	})
	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		if !h.reserveStream(sess) {
			log.Warn("refusing data channel: limit reached", "client", msg.From)
			_ = dc.Close()
			return
		}
		var release sync.Once
		done := func() { release.Do(func() { h.releaseStream(sess) }) }
		dc.OnClose(done) // covers channels that never open
		dc.OnOpen(func() {
			s, err := openStream(pc, dc, true)
			if err != nil {
				log.Warn("open data channel", "err", err)
				done()
				return
			}
			go func() {
				defer done()
				h.serveStream(ctx, key, sess, s)
			}()
		})
	})

	if err := pc.SetRemoteDescription(offer); err != nil {
		h.drop(key, pc)
		return err
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		h.drop(key, pc)
		return err
	}
	if err := pc.SetLocalDescription(answer); err != nil {
		h.drop(key, pc)
		return err
	}
	payload, _ := json.Marshal(*pc.LocalDescription())
	if err := conn.Send(signaling.Message{Type: signaling.TypeAnswer, To: msg.From, Session: msg.Session, Payload: payload}); err != nil {
		h.drop(key, pc)
		return err
	}
	tr.open()
	return nil
}

// admit registers a new connection if the limits allow it.
func (h *Host) admit(key string, pc *webrtc.PeerConnection) (*session, error) {
	h.mu.Lock()
	old := h.sessions[key]
	pending, total := 0, 0
	for k, s := range h.sessions {
		if k == key {
			continue // about to be replaced
		}
		total++
		if !s.trusted {
			pending++
		}
	}
	if pending >= h.Limits.Pending || total >= h.Limits.Sessions {
		h.mu.Unlock()
		return nil, errors.New("host is busy, try again shortly")
	}
	s := &session{pc: pc}
	s.expiry = time.AfterFunc(h.Limits.AuthWindow, func() {
		h.mu.Lock()
		trusted := s.trusted
		h.mu.Unlock()
		if !trusted {
			h.cfg.logger().Warn("dropping connection that did not authenticate")
			h.drop(key, pc)
		}
	})
	h.sessions[key] = s
	h.mu.Unlock()
	if old != nil {
		old.expiry.Stop()
		_ = old.pc.Close()
	}
	return s, nil
}

func (h *Host) reserveStream(s *session) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	limit := h.Limits.PendingStreams
	if s.trusted {
		limit = h.Limits.Streams
	}
	if s.failed || s.streams >= limit {
		return false
	}
	s.streams++
	return true
}

func (h *Host) releaseStream(s *session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s.streams--
}

// serveStream authenticates a stream and passes it to the handler.
func (h *Host) serveStream(ctx context.Context, key string, sess *session, s *stream) {
	if err := h.auth(s); err != nil {
		h.cfg.logger().Warn("rejecting stream", "err", err)
		_ = s.Close()
		h.mu.Lock()
		discard := !sess.trusted
		sess.failed = discard
		h.mu.Unlock()
		if discard {
			// A moment for the close to reach the client, then hang up.
			time.AfterFunc(500*time.Millisecond, func() { h.drop(key, sess.pc) })
		}
		return
	}
	h.mu.Lock()
	sess.trusted = true
	sess.expiry.Stop()
	h.mu.Unlock()
	h.handler(ctx, s)
}

func (h *Host) handleCandidate(msg signaling.Message) {
	h.mu.Lock()
	var pc *webrtc.PeerConnection
	if s := h.sessions[sessionKey(msg)]; s != nil {
		pc = s.pc
	}
	h.mu.Unlock()
	if pc == nil {
		return
	}
	var c webrtc.ICECandidateInit
	if err := json.Unmarshal(msg.Payload, &c); err != nil {
		return
	}
	if err := pc.AddICECandidate(c); err != nil {
		h.cfg.logger().Debug("add candidate", "err", err)
	}
}

func (h *Host) drop(key string, pc *webrtc.PeerConnection) {
	h.mu.Lock()
	if s := h.sessions[key]; s != nil && s.pc == pc {
		s.expiry.Stop()
		delete(h.sessions, key)
	}
	h.mu.Unlock()
	_ = pc.Close()
}

func (h *Host) closeAll() {
	h.mu.Lock()
	sessions := h.sessions
	h.sessions = make(map[string]*session)
	h.mu.Unlock()
	// Closed without the lock: closing runs callbacks that take it.
	for _, s := range sessions {
		s.expiry.Stop()
		_ = s.pc.Close()
	}
}
