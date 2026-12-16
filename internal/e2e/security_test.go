package e2e

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"wftp/internal/agent"
	"wftp/internal/auth"
	"wftp/internal/peer"
	"wftp/internal/signaling"
)

func signalServer(t *testing.T) (context.Context, peer.Config) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())
	sig := httptest.NewServer(signaling.NewServer(log).Handler())
	t.Cleanup(sig.Close)
	t.Cleanup(cancel)
	return ctx, peer.Config{SignalURL: "ws" + strings.TrimPrefix(sig.URL, "http"), Logger: log, AccessToken: signaling.AccessToken(secret)}
}

// trustAnyone plays a peer that skips the handshake.
func trustAnyone(peer.Stream) error { return nil }

// An attacker without the secret (for instance the signaling server itself,
// which sees the access token) terminates both encrypted connections and
// copies bytes between them. Neither side may accept the other.
func TestRelayAttackFails(t *testing.T) {
	ctx, cfg := signalServer(t)
	list := filepath.Join(t.TempDir(), "devices.json")
	allow(t, list, nil)
	go agent.Run(ctx, agent.Config{Peer: cfg, ID: "real", Devices: list, Root: t.TempDir()})

	upstream := peer.NewClient(cfg, "real", trustAnyone)
	t.Cleanup(func() { upstream.Close() })
	relayed := make(chan struct{}, 16)
	evil := peer.NewHost(cfg, "evil", trustAnyone, func(ctx context.Context, victim io.ReadWriteCloser) {
		defer victim.Close()
		host, err := upstream.OpenStream(ctx)
		if err != nil {
			return
		}
		defer host.Close()
		go io.Copy(host, victim)
		buf := make([]byte, 4096)
		for {
			n, err := host.Read(buf)
			if err != nil {
				return
			}
			relayed <- struct{}{}
			if _, err := victim.Write(buf[:n]); err != nil {
				return
			}
		}
	})
	go evil.Run(ctx)
	time.Sleep(500 * time.Millisecond)

	client := peer.NewClient(cfg, "evil", clientAuth(secret))
	t.Cleanup(func() { client.Close() })
	_, err := client.OpenStream(ctx)
	if !errors.Is(err, auth.ErrAuthFailed) {
		t.Fatalf("handshake through an attacker: %v", err)
	}
	if len(relayed) == 0 {
		t.Fatal("the attacker never reached the host, so nothing was tested")
	}
}

// startHost runs a host with the given limits whose handshake succeeds only
// when the client sends "k".
func startHost(t *testing.T, ctx context.Context, cfg peer.Config, limits peer.Limits) {
	t.Helper()
	host := peer.NewHost(cfg, "h", func(s peer.Stream) error {
		b := make([]byte, 1)
		if _, err := io.ReadFull(s, b); err != nil || b[0] != 'k' {
			return errors.New("no")
		}
		_, err := s.Write(b)
		return err
	}, func(_ context.Context, s io.ReadWriteCloser) {
		defer s.Close()
		_, _ = io.Copy(s, s) // echo
	})
	host.Limits = limits
	go host.Run(ctx)
	time.Sleep(300 * time.Millisecond)
}

// say sends msg and reports whether it comes back within d.
func say(s peer.Stream, msg string, d time.Duration) error {
	if err := s.SetDeadline(time.Now().Add(d)); err != nil {
		return err
	}
	if _, err := s.Write([]byte(msg)); err != nil {
		return err
	}
	_, err := io.ReadFull(s, make([]byte, len(msg)))
	return err
}

func open(t *testing.T, ctx context.Context, cfg peer.Config, a peer.Authenticator) (*peer.Client, peer.Stream, error) {
	t.Helper()
	c := peer.NewClient(cfg, "h", a)
	t.Cleanup(func() { c.Close() })
	s, err := c.OpenStream(ctx)
	return c, s, err
}

func knowsKey(s peer.Stream) error { return say(s, "k", 5*time.Second) }

func TestSilentConnectionIsDropped(t *testing.T) {
	ctx, cfg := signalServer(t)
	limits := peer.DefaultLimits
	limits.AuthWindow = time.Second
	startHost(t, ctx, cfg, limits)

	_, silent, err := open(t, ctx, cfg, trustAnyone)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	if say(silent, "k", 2*time.Second) == nil {
		t.Fatal("connection still usable after the window to authenticate")
	}
}

func TestAuthenticatedConnectionOutlivesWindow(t *testing.T) {
	ctx, cfg := signalServer(t)
	limits := peer.DefaultLimits
	limits.AuthWindow = time.Second
	startHost(t, ctx, cfg, limits)

	_, s, err := open(t, ctx, cfg, knowsKey)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	if err := say(s, "still here", 5*time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestPendingConnectionsAreLimited(t *testing.T) {
	ctx, cfg := signalServer(t)
	limits := peer.DefaultLimits
	limits.Pending = 1
	startHost(t, ctx, cfg, limits)

	_, first, err := open(t, ctx, cfg, trustAnyone)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := open(t, ctx, cfg, trustAnyone); err == nil || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("second unauthenticated connection: %v", err)
	}
	// once the first proves itself, the slot is free again
	if err := say(first, "k", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if _, _, err := open(t, ctx, cfg, knowsKey); err != nil {
		t.Fatal(err)
	}
}

func TestStreamsAreLimited(t *testing.T) {
	ctx, cfg := signalServer(t)
	limits := peer.DefaultLimits
	limits.Streams = 2
	startHost(t, ctx, cfg, limits)

	// an authenticator that gives up quickly when the host refuses the channel
	quick := func(s peer.Stream) error {
		if err := say(s, "k", 2*time.Second); err != nil {
			return err
		}
		return s.SetDeadline(time.Time{})
	}
	client, first, err := open(t, ctx, cfg, quick)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.OpenStream(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := client.OpenStream(ctx); err == nil {
		t.Fatal("opened more streams than the limit")
	}
	// the refusal must not harm streams already open, and closing frees a slot
	if err := say(first, "still here", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	first.Close()
	time.Sleep(500 * time.Millisecond)
	if _, err := client.OpenStream(ctx); err != nil {
		t.Fatal(err)
	}
}
