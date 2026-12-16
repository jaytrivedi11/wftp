package e2e

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pion/turn/v5"

	"wftp/internal/agent"
	"wftp/internal/peer"
	"wftp/internal/signaling"
)

// turnServer runs a real TURN server that, like coturn with use-auth-secret,
// accepts only credentials derived from secret.
func turnServer(t *testing.T, secret string) string {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv, err := turn.NewServer(turn.ServerConfig{
		Realm:       "wftp",
		AuthHandler: turn.LongTermTURNRESTAuthHandler(secret, nil),
		PacketConnConfigs: []turn.PacketConnConfig{{
			PacketConn: conn,
			RelayAddressGenerator: &turn.RelayAddressGeneratorStatic{
				RelayAddress: net.ParseIP("127.0.0.1"), Address: "127.0.0.1",
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	return conn.LocalAddr().String()
}

// relayStack connects through TURN only; signalSecret is what the signaling
// server derives credentials from.
func relayStack(t *testing.T, signalSecret string) error {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	sig := signaling.NewServer(log)
	sig.TURN = signaling.TURN{Address: turnServer(t, "turn-secret"), Secret: signalSecret}
	web := httptest.NewServer(sig.Handler())
	t.Cleanup(web.Close)
	t.Cleanup(cancel)

	cfg := peer.Config{SignalURL: "ws" + strings.TrimPrefix(web.URL, "http"), Logger: log, AccessToken: signaling.AccessToken(secret)}
	list := filepath.Join(t.TempDir(), "devices.json")
	allow(t, list, nil)
	go agent.Run(ctx, agent.Config{Peer: cfg, ID: "h", Devices: list, Root: t.TempDir()})
	time.Sleep(300 * time.Millisecond)

	cfg.RelayOnly = true
	client := peer.NewClient(cfg, "h", clientAuth(secret))
	t.Cleanup(func() { client.Close() })
	s, err := client.OpenStream(ctx)
	if err != nil {
		return err
	}
	return s.Close()
}

// The credentials the signaling server issues must be accepted by the relay,
// and the handshake must work across it.
func TestConnectThroughTURN(t *testing.T) {
	if err := relayStack(t, "turn-secret"); err != nil {
		t.Fatal(err)
	}
}

// Without valid credentials there is no relay, which also shows that the test
// above really went through it.
func TestTURNRejectsWrongSecret(t *testing.T) {
	if err := relayStack(t, "not-the-secret"); err == nil {
		t.Fatal("connected through the relay with bad credentials")
	}
}
