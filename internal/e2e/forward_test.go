package e2e

import (
	"context"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"wftp/internal/agent"
	"wftp/internal/auth"
	"wftp/internal/devices"
	"wftp/internal/gateway"
	"wftp/internal/peer"
)

// echoServer sends back whatever it receives.
func echoServer(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); io.Copy(c, c) }()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func TestPortForwarding(t *testing.T) {
	ctx, cfg := signalServer(t)
	port, other := echoServer(t), echoServer(t)
	list := filepath.Join(t.TempDir(), "devices.json")
	allow(t, list, func(d *devices.Device) { d.Ports = []int{port} })
	go agent.Run(ctx, agent.Config{Peer: cfg, ID: "fwd", Devices: list, Root: t.TempDir(), Forward: true})
	time.Sleep(300 * time.Millisecond)

	client := peer.NewClient(cfg, "fwd", func(s peer.Stream) error {
		return auth.Client(s, deviceID, auth.Key(secret, ""), s.ChannelBinding())
	})
	defer client.Close()

	echo := func(rw io.ReadWriter) {
		t.Helper()
		want := strings.Repeat("remote desktop ", 20000)
		go io.WriteString(rw, want)
		got := make([]byte, len(want))
		if _, err := io.ReadFull(rw, got); err != nil || string(got) != want {
			t.Fatal("echo failed:", err)
		}
	}

	s, err := client.OpenPort(ctx, port)
	if err != nil {
		t.Fatal(err)
	}
	echo(s)

	if _, err := client.OpenPort(ctx, other); err == nil || !strings.Contains(err.Error(), "may not use") {
		t.Fatal("port that is not listed:", err)
	}

	// through the local SSH server, as the desktop app and "ssh -L" do
	gw, err := gateway.Listen(gateway.Config{Listen: "127.0.0.1:0", Password: "pw", Logger: cfg.Logger,
		OpenPort: func(ctx context.Context, p int) (io.ReadWriteCloser, error) { return client.OpenPort(ctx, p) }})
	if err != nil {
		t.Fatal(err)
	}
	go gw.Serve(ctx)
	sc, err := ssh.Dial("tcp", gw.Addr().String(), &ssh.ClientConfig{User: "u",
		Auth: []ssh.AuthMethod{ssh.Password("pw")}, HostKeyCallback: ssh.InsecureIgnoreHostKey()})
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()
	through, err := sc.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	echo(through)
	if _, err := sc.Dial("tcp", net.JoinHostPort("example.com", "80")); err == nil {
		t.Fatal("reached another machine")
	}

	// taking the port away ends what is open
	allow(t, list, nil)
	_ = s.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := s.Read(make([]byte, 1)); err != io.EOF {
		t.Fatal("still open:", err)
	}
	if _, err := client.OpenPort(ctx, port); err == nil {
		t.Fatal("opened after the port was taken away")
	}
}
