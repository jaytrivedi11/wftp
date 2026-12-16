// Package auth implements the mutual shared-secret handshake run on every
// new data channel before any file protocol bytes flow.
//
// The secret itself never crosses the wire; each side proves knowledge of it
// with an HMAC over two fresh nonces and the channel binding, a value derived
// from the certificates of the encrypted connection the handshake runs on:
//
//	host   -> client : nonceH
//	client -> host   : device || nonceC || HMAC(key, "wftp3 client" || device || nonceH || nonceC || binding)
//	host   -> client : HMAC(key, "wftp3 host" || device || nonceH || nonceC || binding)
//
// Every device has its own key, so the host can tell devices apart and remove
// one without touching the others.
//
// Someone sitting between the two sides has to use their own certificates, so
// the two ends compute different bindings and relayed proofs do not verify.
package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"time"
)

const (
	nonceLen = 32
	// IDLen is the length of a device ID.
	IDLen = 16
	// BindingLen is the required length of a channel binding.
	BindingLen = sha256.Size
)

// Timeout bounds the whole handshake.
var Timeout = 10 * time.Second

// ErrAuthFailed is returned when the peer cannot prove it knows the secret.
var ErrAuthFailed = errors.New("auth: authentication failed (access removed or expired, wrong password, an out-of-date wftp on one side, or a tampered connection)")

// Conn is what the handshake runs over.
type Conn interface {
	io.ReadWriter
	SetDeadline(time.Time) error
}

// Key derives a device's handshake key from its secret and optional password.
func Key(secret, password string) []byte {
	if password == "" {
		return []byte(secret)
	}
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte("wftp password\x00" + password))
	return m.Sum(nil)
}

func mac(key []byte, role, device string, nh, nc, binding []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte("wftp3 " + role))
	m.Write([]byte(device))
	m.Write(nh)
	m.Write(nc)
	m.Write(binding)
	return m.Sum(nil)
}

// begin validates the binding and starts the clock. The returned function
// removes the deadline again.
func begin(c Conn, binding []byte) (func() error, error) {
	if len(binding) != BindingLen {
		return nil, errors.New("auth: missing channel binding")
	}
	if err := c.SetDeadline(time.Now().Add(Timeout)); err != nil {
		return nil, fmt.Errorf("auth: set deadline: %w", err)
	}
	return func() error { return c.SetDeadline(time.Time{}) }, nil
}

// Server runs the host side of the handshake over c. lookup returns the key of
// a device that may connect. The device ID is returned even on failure, once it
// is known.
func Server(c Conn, lookup func(device string) ([]byte, bool), binding []byte) (string, error) {
	done, err := begin(c, binding)
	if err != nil {
		return "", err
	}
	nh := make([]byte, nonceLen)
	if _, err := rand.Read(nh); err != nil {
		return "", err
	}
	if _, err := c.Write(nh); err != nil {
		return "", fmt.Errorf("auth: send nonce: %w", err)
	}
	resp := make([]byte, IDLen+nonceLen+sha256.Size)
	if _, err := io.ReadFull(c, resp); err != nil {
		return "", fmt.Errorf("auth: read response: %w", err)
	}
	device, nc, got := string(resp[:IDLen]), resp[IDLen:IDLen+nonceLen], resp[IDLen+nonceLen:]
	key, ok := lookup(device)
	if !ok || !hmac.Equal(got, mac(key, "client", device, nh, nc, binding)) {
		return device, ErrAuthFailed
	}
	if _, err := c.Write(mac(key, "host", device, nh, nc, binding)); err != nil {
		return device, fmt.Errorf("auth: send proof: %w", err)
	}
	return device, done()
}

// Client runs the client side of the handshake over c and verifies the host.
func Client(c Conn, device string, key, binding []byte) error {
	if len(device) != IDLen {
		return errors.New("auth: this device has not been added to the host")
	}
	done, err := begin(c, binding)
	if err != nil {
		return err
	}
	nh := make([]byte, nonceLen)
	if _, err := io.ReadFull(c, nh); err != nil {
		return fmt.Errorf("auth: read nonce: %w", err)
	}
	nc := make([]byte, nonceLen)
	if _, err := rand.Read(nc); err != nil {
		return err
	}
	out := append(append([]byte(device), nc...), mac(key, "client", device, nh, nc, binding)...)
	if _, err := c.Write(out); err != nil {
		return fmt.Errorf("auth: send response: %w", err)
	}
	proof := make([]byte, sha256.Size)
	if _, err := io.ReadFull(c, proof); err != nil {
		// The host closes the stream without a proof when it rejects us.
		return ErrAuthFailed
	}
	if !hmac.Equal(proof, mac(key, "host", device, nh, nc, binding)) {
		return ErrAuthFailed
	}
	return done()
}
