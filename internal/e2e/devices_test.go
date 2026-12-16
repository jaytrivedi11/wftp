package e2e

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"
	"time"

	"wftp/internal/agent"
	"wftp/internal/auth"
	"wftp/internal/devices"
	"wftp/internal/pairing"
	"wftp/internal/peer"
)

func TestAddDeviceByCode(t *testing.T) {
	ctx, cfg := signalServer(t)
	code := pairing.NewCode()
	type result struct {
		g   pairing.Grant
		err error
	}
	got := make(chan result, 1)
	wait := func(c string) {
		g, err := pairing.Wait(ctx, cfg.SignalURL, c, "laptop")
		got <- result{g, err}
	}
	save := func(name string) error {
		if name != "laptop" {
			t.Error("name", name)
		}
		return nil
	}

	go wait(code)
	time.Sleep(200 * time.Millisecond)
	if err := pairing.Add(ctx, cfg.SignalURL, code, pairing.Grant{Secret: "s3"}, save); err != nil {
		t.Fatal(err)
	}
	if r := <-got; r.err != nil || r.g.Secret != "s3" {
		t.Fatal(r)
	}

	// Right meeting point, wrong second half: nothing is handed over, and the
	// code is used up.
	go wait("ABCD-EFGH")
	time.Sleep(200 * time.Millisecond)
	refuse := func(string) error { t.Error("saved a device that guessed"); return nil }
	if err := pairing.Add(ctx, cfg.SignalURL, "ABCD-EFGJ", pairing.Grant{Secret: "s3"}, refuse); !errors.Is(err, pairing.ErrWrongCode) {
		t.Fatal(err)
	}
	if r := <-got; r.err == nil || r.g.Secret != "" {
		t.Fatal(r)
	}
	if err := pairing.Add(ctx, cfg.SignalURL, "ABCD-EFGH", pairing.Grant{}, refuse); !errors.Is(err, pairing.ErrNoDevice) {
		t.Fatal(err)
	}

	short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if _, err := pairing.Wait(short, cfg.SignalURL, pairing.NewCode(), "x"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("expired code:", err)
	}
}

// Changing the list takes effect on a running host.
func TestPasswordExpiryAndRemoval(t *testing.T) {
	ctx, cfg := signalServer(t)
	list := filepath.Join(t.TempDir(), "devices.json")
	allow(t, list, func(d *devices.Device) { d.SetPassword("open sesame") })
	go agent.Run(ctx, agent.Config{Peer: cfg, ID: "h2", Devices: list, Root: t.TempDir()})
	time.Sleep(300 * time.Millisecond)

	connect := func(password string) (peer.Stream, error) {
		c := peer.NewClient(cfg, "h2", func(s peer.Stream) error {
			return auth.Client(s, deviceID, auth.Key(secret, password), s.ChannelBinding())
		})
		t.Cleanup(func() { c.Close() })
		return c.OpenStream(ctx)
	}
	closed := func(s peer.Stream) {
		t.Helper()
		_ = s.SetDeadline(time.Now().Add(5 * time.Second))
		// An SFTP server says nothing until asked, so reading ends only on close.
		if _, err := s.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Fatal("session still open:", err)
		}
	}

	for _, wrong := range []string{"", "open sesame "} {
		if _, err := connect(wrong); err == nil {
			t.Fatal("connected with password", wrong)
		}
	}
	s, err := connect("open sesame")
	if err != nil {
		t.Fatal(err)
	}
	// expiry ends a running session and refuses new ones
	allow(t, list, func(d *devices.Device) { d.Expires = time.Now().Add(1500 * time.Millisecond) })
	closed(s) // the key changed: the password was removed
	s, err = connect("")
	if err != nil {
		t.Fatal(err)
	}
	closed(s)
	if _, err := connect(""); err == nil {
		t.Fatal("connected after expiry")
	}

	// a device that was added again, then removed
	allow(t, list, nil)
	time.Sleep(3 * time.Second)
	s, err = connect("")
	if err != nil {
		t.Fatal(err)
	}
	if err := devices.Save(list, nil); err != nil {
		t.Fatal(err)
	}
	closed(s)
	if _, err := connect(""); err == nil {
		t.Fatal("connected after removal")
	}
}
