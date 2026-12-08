package signaling

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var (
	ctx      = context.Background()
	hostKey  = NewKey()
	otherKey = NewKey()
	access   = AccessToken("the shared secret")
	wrong    = AccessToken("a guess")
)

func start(t *testing.T, configure func(*Server)) string {
	t.Helper()
	s := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)))
	if configure != nil {
		configure(s)
	}
	web := httptest.NewServer(s.Handler())
	t.Cleanup(web.Close)
	return "ws" + strings.TrimPrefix(web.URL, "http")
}

func asHost(key string) Auth    { return Auth{HostKey: key, AccessToken: access} }
func asClient(host string) Auth { return Auth{Host: host, AccessToken: access} }

func dial(t *testing.T, url, id string, a Auth) (*Conn, error) {
	t.Helper()
	c, err := Dial(ctx, url, id, a)
	if err == nil {
		t.Cleanup(func() { c.Close() })
	}
	return c, err
}

func mustDial(t *testing.T, url, id string, a Auth) *Conn {
	t.Helper()
	c, err := dial(t, url, id, a)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// disconnect closes c and waits until the server has noticed.
func disconnect(c *Conn) {
	c.Close()
	time.Sleep(100 * time.Millisecond)
}

func TestHostIDBelongsToItsKey(t *testing.T) {
	url := start(t, nil)
	disconnect(mustDial(t, url, "mac", asHost(hostKey)))

	// offline hosts keep their ID
	if _, err := dial(t, url, "mac", asHost(otherKey)); err == nil {
		t.Fatal("another key took the ID")
	}
	// knowing the shared secret is not enough either
	if _, err := dial(t, url, "mac", Auth{AccessToken: access}); err == nil {
		t.Fatal("registered without a key")
	}
	mustDial(t, url, "mac", asHost(hostKey))
}

func TestClientNeedsAccessToken(t *testing.T) {
	url := start(t, nil)
	mustDial(t, url, "mac", asHost(hostKey))
	for name, a := range map[string]Auth{
		"wrong secret": {Host: "mac", AccessToken: wrong},
		"no token":     {Host: "mac"},
		"unknown host": asClient("nobody"),
	} {
		if _, err := dial(t, url, "c1", a); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	mustDial(t, url, "c1", asClient("mac"))
}

// A client using a host's ID as its own must not receive that host's traffic.
func TestClientCannotImpersonateHost(t *testing.T) {
	url := start(t, nil)
	disconnect(mustDial(t, url, "mac", asHost(hostKey)))
	imposter := mustDial(t, url, "mac", asClient("mac"))
	client := mustDial(t, url, "c1", asClient("mac"))

	if err := client.Send(Message{Type: TypeOffer, To: "mac"}); err != nil {
		t.Fatal(err)
	}
	if m, err := client.Receive(); err != nil || m.Type != TypeError {
		t.Fatalf("offer to an offline host: %+v, %v", m, err)
	}
	_ = imposter.ws.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if m, err := imposter.Receive(); err == nil {
		t.Fatalf("a client received the host's message: %+v", m)
	}
}

func TestMessagesStayBetweenHostAndItsClients(t *testing.T) {
	url := start(t, nil)
	a := mustDial(t, url, "a", asHost(hostKey))
	b := mustDial(t, url, "b", asHost(otherKey))
	client := mustDial(t, url, "c1", asClient("a"))

	expectError := func(c *Conn, to string) {
		t.Helper()
		if err := c.Send(Message{Type: TypeOffer, To: to}); err != nil {
			t.Fatal(err)
		}
		if m, err := c.Receive(); err != nil || m.Type != TypeError {
			t.Fatalf("to %s: %+v, %v", to, m, err)
		}
	}
	expectError(client, "b") // not its host
	expectError(b, "c1")     // not its client

	if err := client.Send(Message{Type: TypeOffer, To: "a"}); err != nil {
		t.Fatal(err)
	}
	if m, err := a.Receive(); err != nil || m.Type != TypeOffer || m.From != "c1" {
		t.Fatalf("host got %+v, %v", m, err)
	}
}

func TestRegistrationToken(t *testing.T) {
	url := start(t, func(s *Server) { s.RegistrationToken = "let-me-in" })
	if _, err := dial(t, url, "mac", asHost(hostKey)); err == nil {
		t.Fatal("registered without the token")
	}
	a := asHost(hostKey)
	a.RegistrationToken = "let-me-in"
	disconnect(mustDial(t, url, "mac", a))
	// needed once only
	mustDial(t, url, "mac", asHost(hostKey))
}

func TestClaimsSurviveRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hosts.json")
	use := func(s *Server) {
		if err := s.UseRegistry(path); err != nil {
			t.Fatal(err)
		}
	}
	disconnect(mustDial(t, start(t, use), "mac", asHost(hostKey)))

	url := start(t, use)
	if _, err := dial(t, url, "mac", asHost(otherKey)); err == nil {
		t.Fatal("claim was forgotten")
	}
	mustDial(t, url, "c1", asClient("mac"))
}

func TestTURNCredentialsNeedAuth(t *testing.T) {
	url := start(t, func(s *Server) { s.TURN = TURN{Address: "example:3478", Secret: "x"} })
	if _, err := FetchICE(ctx, url, "mac", asHost(hostKey)); err == nil {
		t.Fatal("credentials for an unregistered host")
	}
	mustDial(t, url, "mac", asHost(hostKey))

	for name, a := range map[string]Auth{"other key": asHost(otherKey), "none": {}} {
		if _, err := FetchICE(ctx, url, "mac", a); err == nil {
			t.Errorf("%s: got credentials", name)
		}
	}
	if _, err := FetchICE(ctx, url, "c1", Auth{Host: "mac", AccessToken: wrong}); err == nil {
		t.Error("wrong secret: got credentials")
	}
	for id, a := range map[string]Auth{"mac": asHost(hostKey), "c1": asClient("mac")} {
		got, err := FetchICE(ctx, url, id, a)
		if err != nil || len(got) != 2 || got[1].Credential == "" {
			t.Errorf("%s: %+v, %v", id, got, err)
		}
	}
}
