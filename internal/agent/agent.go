// Package agent wires the host side together: WebRTC peer + authentication +
// SFTP file server, for the devices in the host's list.
package agent

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"wftp/internal/auth"
	"wftp/internal/devices"
	"wftp/internal/fsserver"
	"wftp/internal/peer"
	"wftp/internal/pipe"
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
	// Forward lets devices reach the ports listed for them.
	Forward bool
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
		d, ok := g.find(was.ID)
		port, forwarding := peer.PortOf(s.Label())
		if !ok || !slices.Equal(d.Key, was.Key) || (forwarding && !slices.Contains(d.Ports, port)) {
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

// forward connects s to a port of this machine, if the device may reach it.
func forward(s peer.Stream, enabled bool, d devices.Device, port int, log *slog.Logger) {
	var conn net.Conn
	var err error
	switch {
	case !enabled:
		err = errors.New("this host does not forward ports")
	case !slices.Contains(d.Ports, port):
		err = fmt.Errorf("this device may not use port %d", port)
	default:
		// Only this machine: never others on its network.
		if conn, err = net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 10*time.Second); err != nil {
			err = fmt.Errorf("nothing is listening on port %d", port)
		}
	}
	if werr := peer.WriteStatus(s, err); err != nil || werr != nil {
		log.Warn("port forwarding refused", "device", d.Name, "port", port, "err", errors.Join(err, werr))
		if conn != nil {
			_ = conn.Close()
		}
		time.Sleep(500 * time.Millisecond) // let the answer arrive before closing
		return
	}
	log.Info("port forwarding started", "device", d.Name, "port", port)
	pipe.Both(s, conn)
	log.Info("port forwarding ended", "device", d.Name, "port", port)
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
		device, allowed := g.sessions[s]
		g.mu.Unlock()
		if !allowed { // removed since it authenticated
			return
		}
		name := device.Name
		defer g.done(s)
		if port, ok := peer.PortOf(s.Label()); ok {
			forward(s, cfg.Forward, device, port, log)
			return
		}
		if s.Label() != peer.SFTPLabel {
			return
		}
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
