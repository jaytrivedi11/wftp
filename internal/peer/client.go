package peer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"

	"wftp/internal/signaling"
)

const connectTimeout = 30 * time.Second

// Authenticator proves both sides to each other on a new stream.
type Authenticator func(Stream) error

// Client opens streams to one remote Host. A single PeerConnection is shared
// and re-established on demand; every stream is its own data channel.
type Client struct {
	cfg    Config
	hostID string
	api    *webrtc.API
	auth   Authenticator

	mu sync.Mutex
	pc *webrtc.PeerConnection
	// trusted is the connection on which a stream has authenticated.
	trusted *webrtc.PeerConnection
}

// NewClient creates a client that talks to the host registered as hostID.
// Every stream is authenticated with auth before it is handed out.
func NewClient(cfg Config, hostID string, auth Authenticator) *Client {
	return &Client{cfg: cfg, hostID: hostID, api: newAPI(), auth: auth}
}

// Close tears down the shared PeerConnection.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pc == nil {
		return nil
	}
	err := c.pc.Close()
	c.pc = nil
	return err
}

type pendingStream struct {
	dc     *webrtc.DataChannel
	opened chan openResult
}

type openResult struct {
	s   *stream
	err error
}

func newPending(pc *webrtc.PeerConnection, label string) (*pendingStream, error) {
	dc, err := pc.CreateDataChannel(label, nil)
	if err != nil {
		return nil, err
	}
	p := &pendingStream{dc: dc, opened: make(chan openResult, 1)}
	dc.OnOpen(func() {
		s, err := openStream(pc, dc, false)
		p.opened <- openResult{s: s, err: err}
	})
	return p, nil
}

// OpenStream returns a new authenticated stream to the host, connecting first
// if necessary.
func (c *Client) OpenStream(ctx context.Context) (Stream, error) {
	return c.openAs(ctx, SFTPLabel)
}

// OpenPort returns a stream carrying a TCP connection to port on the host's
// own machine, if the host allows this device to reach it.
func (c *Client) OpenPort(ctx context.Context, port int) (Stream, error) {
	s, err := c.openAs(ctx, PortLabel(port))
	if err != nil {
		return nil, err
	}
	if err := readStatus(s); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

func (c *Client) openAs(ctx context.Context, label string) (Stream, error) {
	s, pc, err := c.open(ctx, label)
	if err != nil {
		return nil, err
	}
	err = c.auth(s)

	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil {
		c.trusted = pc
		return s, nil
	}
	_ = s.Close()
	// The host discards a connection that never authenticated, so do we.
	if c.pc == pc && c.trusted != pc {
		_ = pc.Close()
		c.pc = nil
	}
	return nil, err
}

// open returns a not yet authenticated stream and the connection carrying it.
func (c *Client) open(ctx context.Context, label string) (*stream, *webrtc.PeerConnection, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	var pend *pendingStream
	var err error
	if c.pc != nil && c.pc.ConnectionState() == webrtc.PeerConnectionStateConnected {
		pend, err = newPending(c.pc, label)
	} else {
		pend, err = c.connect(ctx, label)
	}
	if err != nil {
		return nil, nil, err
	}
	select {
	case r := <-pend.opened:
		if r.err != nil {
			return nil, nil, r.err
		}
		return r.s, c.pc, nil
	case <-ctx.Done():
		_ = pend.dc.Close()
		return nil, nil, ctx.Err()
	case <-time.After(connectTimeout):
		_ = pend.dc.Close()
		return nil, nil, errors.New("peer: timed out opening data channel")
	}
}

// connect negotiates a fresh PeerConnection and returns the first pending
// data channel (which must exist before the offer so SCTP is negotiated).
func (c *Client) connect(ctx context.Context, label string) (*pendingStream, error) {
	if c.pc != nil {
		_ = c.pc.Close()
		c.pc = nil
	}
	log := c.cfg.logger()
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()

	clientID := randomID()
	sigAuth := signaling.Auth{Host: c.hostID, AccessToken: c.cfg.AccessToken}
	config, err := c.cfg.sessionConfig(c.cfg.offeredICE(ctx, clientID, sigAuth))
	if err != nil {
		return nil, err
	}
	pc, err := c.api.NewPeerConnection(config)
	if err != nil {
		return nil, err
	}
	pend, err := newPending(pc, label)
	if err != nil {
		_ = pc.Close()
		return nil, err
	}

	session := randomID()
	sig, err := signaling.Dial(ctx, c.cfg.SignalURL, clientID, sigAuth)
	if err != nil {
		_ = pc.Close()
		return nil, err
	}
	defer sig.Close()
	go func() {
		<-ctx.Done()
		_ = sig.Close()
	}()

	tr := newTrickle(func(ci webrtc.ICECandidateInit) {
		payload, _ := json.Marshal(ci)
		_ = sig.Send(signaling.Message{Type: signaling.TypeCandidate, To: c.hostID, Session: session, Payload: payload})
	})
	pc.OnICECandidate(func(ci *webrtc.ICECandidate) {
		if ci != nil {
			tr.add(ci.ToJSON())
		}
	})
	connected := make(chan struct{})
	var once sync.Once
	failed := make(chan struct{})
	var failOnce sync.Once
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		log.Debug("client peer connection state", "state", s.String())
		switch s {
		case webrtc.PeerConnectionStateConnected:
			once.Do(func() { close(connected) })
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
			failOnce.Do(func() { close(failed) })
		}
	})

	offer, err := pc.CreateOffer(nil)
	if err != nil {
		_ = pc.Close()
		return nil, err
	}
	if err := pc.SetLocalDescription(offer); err != nil {
		_ = pc.Close()
		return nil, err
	}
	payload, _ := json.Marshal(*pc.LocalDescription())
	if err := sig.Send(signaling.Message{Type: signaling.TypeOffer, To: c.hostID, Session: session, Payload: payload}); err != nil {
		_ = pc.Close()
		return nil, err
	}
	tr.open()

	// Process signaling replies until the peer connection is up.
	sigErr := make(chan error, 1)
	go func() {
		var haveAnswer bool
		var pending []webrtc.ICECandidateInit
		for {
			msg, err := sig.Receive()
			if err != nil {
				sigErr <- err
				return
			}
			if msg.Session != session {
				continue
			}
			switch msg.Type {
			case signaling.TypeAnswer:
				var ans webrtc.SessionDescription
				if err := json.Unmarshal(msg.Payload, &ans); err != nil {
					sigErr <- err
					return
				}
				if err := pc.SetRemoteDescription(ans); err != nil {
					sigErr <- err
					return
				}
				haveAnswer = true
				for _, ci := range pending {
					_ = pc.AddICECandidate(ci)
				}
				pending = nil
			case signaling.TypeCandidate:
				var ci webrtc.ICECandidateInit
				if err := json.Unmarshal(msg.Payload, &ci); err != nil {
					continue
				}
				if haveAnswer {
					_ = pc.AddICECandidate(ci)
				} else {
					pending = append(pending, ci)
				}
			case signaling.TypeError:
				var text string
				_ = json.Unmarshal(msg.Payload, &text)
				sigErr <- fmt.Errorf("signaling: %s", text)
				return
			}
		}
	}()

	select {
	case <-connected:
		c.pc = pc
		return pend, nil
	case err := <-sigErr:
		_ = pc.Close()
		return nil, fmt.Errorf("peer: signaling failed: %w", err)
	case <-failed:
		_ = pc.Close()
		return nil, errors.New("peer: connection failed")
	case <-ctx.Done():
		_ = pc.Close()
		return nil, fmt.Errorf("peer: connect: %w", ctx.Err())
	}
}
