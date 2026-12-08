package auth

import (
	"bytes"
	"errors"
	"net"
	"os"
	"testing"
	"time"
)

var (
	bindingA = bytes.Repeat([]byte{1}, BindingLen)
	bindingB = bytes.Repeat([]byte{2}, BindingLen)
)

func run(t *testing.T, hostSecret, clientSecret string, hostBinding, clientBinding []byte) (srvErr, cliErr error) {
	t.Helper()
	a, b := net.Pipe()
	done := make(chan error, 1)
	go func() {
		err := Server(a, []byte(hostSecret), hostBinding)
		if err != nil {
			a.Close() // like the real host: close on failure
		}
		done <- err
	}()
	cliErr = Client(b, []byte(clientSecret), clientBinding)
	srvErr = <-done
	a.Close()
	b.Close()
	return srvErr, cliErr
}

func TestHandshakeOK(t *testing.T) {
	if s, c := run(t, "s3cret", "s3cret", bindingA, bindingA); s != nil || c != nil {
		t.Fatalf("server=%v client=%v", s, c)
	}
}

func TestHandshakeWrongSecret(t *testing.T) {
	s, c := run(t, "right", "wrong", bindingA, bindingA)
	if !errors.Is(s, ErrAuthFailed) || !errors.Is(c, ErrAuthFailed) {
		t.Fatalf("server=%v client=%v", s, c)
	}
}

// Both know the secret, but they are not on the same encrypted connection.
func TestHandshakeDifferentConnections(t *testing.T) {
	s, c := run(t, "s3cret", "s3cret", bindingA, bindingB)
	if !errors.Is(s, ErrAuthFailed) || !errors.Is(c, ErrAuthFailed) {
		t.Fatalf("server=%v client=%v", s, c)
	}
}

func TestHandshakeNeedsBinding(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	if Server(a, []byte("s"), nil) == nil || Client(b, []byte("s"), nil) == nil {
		t.Fatal("ran without a channel binding")
	}
}

func TestHandshakeTimesOut(t *testing.T) {
	old := Timeout
	Timeout = 100 * time.Millisecond
	defer func() { Timeout = old }()

	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	go func() { // read the nonce, then stay silent
		_, _ = b.Read(make([]byte, 64))
	}()
	if err := Server(a, []byte("s"), bindingA); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("server = %v", err)
	}
}
