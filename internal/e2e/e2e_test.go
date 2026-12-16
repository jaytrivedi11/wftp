// Package e2e exercises the whole stack in-process: signaling server, host
// agent, client gateway and a stock SSH/SFTP client (what Cyberduck does).
package e2e

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"wftp/internal/agent"
	"wftp/internal/auth"
	"wftp/internal/devices"
	"wftp/internal/gateway"
	"wftp/internal/peer"
	"wftp/internal/signaling"
)

const (
	secret   = "test-secret"
	deviceID = "0123456789abcdef"
)

// allow writes a device list holding the test device.
func allow(t *testing.T, path string, change func(*devices.Device)) {
	t.Helper()
	d := devices.Device{ID: deviceID, Name: "test", Secret: secret, Key: auth.Key(secret, "")}
	if change != nil {
		change(&d)
	}
	if err := devices.Save(path, []devices.Device{d}); err != nil {
		t.Fatal(err)
	}
}

func clientAuth(secret string) peer.Authenticator {
	return func(s peer.Stream) error { return auth.Client(s, deviceID, []byte(secret), s.ChannelBinding()) }
}

func startStack(t *testing.T, secretForClient string) (*sftp.Client, string) {
	t.Helper()
	sf, share, err := tryStack(t, secretForClient)
	if err != nil {
		t.Fatal(err)
	}
	return sf, share
}

func tryStack(t *testing.T, secretForClient string) (*sftp.Client, string, error) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	sig := httptest.NewServer(signaling.NewServer(log).Handler())
	t.Cleanup(sig.Close)
	wsURL := "ws" + strings.TrimPrefix(sig.URL, "http")

	share := t.TempDir()
	list := filepath.Join(t.TempDir(), "devices.json")
	allow(t, list, nil)
	go agent.Run(ctx, agent.Config{
		Peer:    peer.Config{SignalURL: wsURL, Logger: log},
		ID:      "testhost",
		Devices: list,
		Root:    share,
	})
	time.Sleep(300 * time.Millisecond) // let the host register

	// The right signaling token even with a wrong secret, so that the
	// end-to-end handshake is what gets tested.
	client := peer.NewClient(peer.Config{SignalURL: wsURL, Logger: log, AccessToken: signaling.AccessToken(secret)}, "testhost", clientAuth(secretForClient))
	t.Cleanup(func() { client.Close() })
	open := func(ctx context.Context) (io.ReadWriteCloser, error) {
		s, err := client.OpenStream(ctx)
		if err != nil {
			return nil, err
		}
		return s, nil
	}
	gw, err := gateway.Listen(gateway.Config{Listen: "127.0.0.1:0", Password: "pw", Open: open, Logger: log})
	if err != nil {
		return nil, "", err
	}
	go gw.Serve(ctx)

	sc, err := ssh.Dial("tcp", gw.Addr().String(), &ssh.ClientConfig{
		User:            "anyone",
		Auth:            []ssh.AuthMethod{ssh.Password("pw")},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         10 * time.Second,
	})
	if err != nil {
		return nil, "", err
	}
	t.Cleanup(func() { sc.Close() })
	sf, err := sftp.NewClient(sc)
	if err != nil {
		return nil, "", err
	}
	t.Cleanup(func() { sf.Close() })
	return sf, share, nil
}

func TestBrowseEditSave(t *testing.T) {
	sf, share := startStack(t, secret)
	if err := os.WriteFile(filepath.Join(share, "hello.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	infos, err := sf.ReadDir("/")
	if err != nil || len(infos) != 1 || infos[0].Name() != "hello.txt" {
		t.Fatalf("ReadDir = %v, %v", infos, err)
	}

	// open + read
	f, err := sf.Open("/hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(f)
	f.Close()
	if string(b) != "hello" {
		t.Fatalf("read %q", b)
	}

	// edit + save (what an external editor round-trip does), with a payload
	// large enough to span many data channel messages
	big := strings.Repeat("0123456789abcdef", 256*1024) // 4 MiB
	w, err := sf.OpenFile("/hello.txt", os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(big)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(share, "hello.txt"))
	if string(got) != big {
		t.Fatalf("saved file differs: %d bytes vs %d", len(got), len(big))
	}

	// mkdir / rename / remove
	if err := sf.Mkdir("/dir"); err != nil {
		t.Fatal(err)
	}
	if err := sf.Rename("/hello.txt", "/dir/moved.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(share, "dir", "moved.txt")); err != nil {
		t.Fatal(err)
	}
	if err := sf.Remove("/dir/moved.txt"); err != nil {
		t.Fatal(err)
	}
}

func TestSandboxEscape(t *testing.T) {
	sf, share := startStack(t, secret)
	outside := filepath.Join(filepath.Dir(share), "outside-secret.txt")
	if err := os.WriteFile(outside, []byte("nope"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(outside) })
	if _, err := sf.Open("/../outside-secret.txt"); err == nil {
		t.Fatal("escaped the share root")
	}
	// symlink pointing outside must not be followable
	if err := os.Symlink(outside, filepath.Join(share, "link")); err != nil {
		t.Fatal(err)
	}
	if f, err := sf.Open("/link"); err == nil {
		b, _ := io.ReadAll(f)
		t.Fatalf("followed symlink out of root: %q", b)
	}
}

func TestWrongSecretRejected(t *testing.T) {
	if _, _, err := tryStack(t, "WRONG"); err == nil {
		t.Fatal("connection with wrong secret succeeded")
	}
}

func TestRenameDoesNotOverwrite(t *testing.T) {
	sf, share := startStack(t, secret)
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(share, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	check := func(name, want string) {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(share, name))
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q, %v; want %q", name, got, err, want)
		}
	}
	write("a", "AAA")
	write("b", "BBB")

	if err := sf.Rename("/a", "/b"); err == nil {
		t.Fatal("rename replaced an existing file")
	}
	check("a", "AAA")
	check("b", "BBB")

	// changing only the letter case must still work
	if err := sf.Rename("/a", "/A"); err != nil {
		t.Fatal(err)
	}
	check("A", "AAA")

	// posix-rename is an explicit request to replace
	if err := sf.PosixRename("/A", "/b"); err != nil {
		t.Fatal(err)
	}
	check("b", "AAA")
}
