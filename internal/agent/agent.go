// Package agent wires the host side together: WebRTC peer + authentication +
// SFTP file server, for the devices in the host's list.
package agent

import (
	"context"
	"crypto/rand"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"wftp/internal/auth"
	"wftp/internal/devices"
	"wftp/internal/fsserver"
	"wftp/internal/peer"
	"wftp/internal/signaling"
)

// Config configures the host agent.
type Config struct {
	Peer peer.Config
	ID   string
	// Devices is the file listing who may connect. Changes take effect at once.
	Devices  string
	Root     string
	ReadOnly bool
}

const (
	checkEvery  = 300 * time.Millisecond
	maxFailures = 5
	lockout     = time.Minute
)

// gate decides who may connect and ends sessions of those who no longer may.
type gate struct {
	path string
	log  *slog.Logger
	// none is offered to signaling when there are no devices.
	none string

	mu       sync.Mutex
	list     []devices.Device
	tokens   string
	sessions map[peer.Stream]devices.Device
	failures map[string]int
	locked   map[string]time.Time
}

// refresh reads the list again and reports whether the signaling tokens changed.
func (g *gate) refresh() bool {
	list, err := devices.Load(g.path)
	if err != nil {
		g.log.Error("read devices; nobody can connect", "err", err)
		list = nil
	}
	now := time.Now()
	var tokens []string
	for _, d := range list {
		if d.Active(now) {
			tokens = append(tokens, signaling.AccessToken(d.Secret))
		}
	}
	joined := pickTokens(tokens, g.none)

	g.mu.Lock()
	defer g.mu.Unlock()
	g.list = list
	for s, was := range g.sessions {
		if d, ok := g.find(was.ID); !ok || !slices.Equal(d.Key, was.Key) {
			g.log.Info("closing session: access removed, expired or changed", "device", was.Name)
			delete(g.sessions, s)
			go s.Close()
		}
	}
	changed := joined != g.tokens
	g.tokens = joined
	return changed
}

func pickTokens(tokens []string, none string) string {
	if len(tokens) == 0 {
		return none
	}
	return strings.Join(tokens, ",")
}

// find returns a device that may connect now. g.mu must be held.
func (g *gate) find(id string) (devices.Device, bool) {
	for _, d := range g.list {
		if d.ID == id && d.Active(time.Now()) {
			return d, true
		}
	}
	return devices.Device{}, false
}

func (g *gate) authenticate(s peer.Stream) error {
	var device devices.Device
	id, err := auth.Server(s, func(id string) ([]byte, bool) {
		g.mu.Lock()
		defer g.mu.Unlock()
		d, ok := g.find(id)
		device = d
		// Too many wrong passwords: refuse for a while.
		return d.Key, ok && time.Now().After(g.locked[id])
	}, s.ChannelBinding())

	g.mu.Lock()
	defer g.mu.Unlock()
	if err != nil {
		if device.Password {
			if g.failures[id]++; g.failures[id] >= maxFailures {
				g.failures[id], g.locked[id] = 0, time.Now().Add(lockout)
				g.log.Warn("too many failed attempts", "device", device.Name, "locked_for", lockout)
			}
		}
		return err
	}
	delete(g.failures, id)
	g.sessions[s] = device
	return nil
}

func (g *gate) done(s peer.Stream) (name string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	name = g.sessions[s].Name
	delete(g.sessions, s)
	return name
}

// Run shares cfg.Root until ctx is cancelled.
func Run(ctx context.Context, cfg Config) error {
	log := cfg.Peer.Logger
	if log == nil {
		log = slog.Default()
	}
	fsrv, err := fsserver.New(cfg.Root, cfg.ReadOnly)
	if err != nil {
		return err
	}
	defer fsrv.Close()

	g := &gate{path: cfg.Devices, log: log, none: signaling.AccessToken(rand.Text()),
		sessions: map[peer.Stream]devices.Device{}, failures: map[string]int{}, locked: map[string]time.Time{}}
	g.refresh()
	reload := make(chan struct{}, 1)
	go func() {
		tick := time.NewTicker(checkEvery)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if g.refresh() {
					select {
					case reload <- struct{}{}:
					default:
					}
				}
			}
		}
	}()

	handler := func(_ context.Context, rwc io.ReadWriteCloser) {
		defer rwc.Close()
		s := rwc.(peer.Stream)
		g.mu.Lock()
		name := g.sessions[s].Name
		g.mu.Unlock()
		defer g.done(s)
		log.Info("sftp session started", "device", name)
		if err := fsrv.Serve(rwc); err != nil {
			log.Warn("sftp session ended with error", "device", name, "err", err)
			return
		}
		log.Info("sftp session ended", "device", name)
	}
	cfg.Peer.Reload = reload
	cfg.Peer.AccessTokens = func() string {
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.tokens
	}
	return peer.NewHost(cfg.Peer, cfg.ID, g.authenticate, handler).Run(ctx)
}
