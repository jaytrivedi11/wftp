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

const testID = "0123456789abcdef"

func only(key string) func(string) ([]byte, bool) {
	return func(id string) ([]byte, bool) { return []byte(key), id == testID }
}

func run(t *testing.T, hostSecret, clientSecret string, hostBinding, clientBinding []byte) (srvErr, cliErr error) {
	t.Helper()
	a, b := net.Pipe()
	done := make(chan error, 1)
	go func() {
		_, err := Server(a, only(hostSecret), hostBinding)
		if err != nil {
			a.Close() // like the real host: close on failure
		}
		done <- err
	}()
	cliErr = Client(b, testID, []byte(clientSecret), clientBinding)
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
	if _, err := Server(a, only("s"), nil); err == nil || Client(b, testID, []byte("s"), nil) == nil {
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
	if _, err := Server(a, only("s"), bindingA); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("server = %v", err)
	}
}
