// Package auth implements the mutual shared-secret handshake run on every
// new data channel before any file protocol bytes flow.
//
// The secret itself never crosses the wire; each side proves knowledge of it
// with an HMAC over two fresh nonces and the channel binding, a value derived
// from the certificates of the encrypted connection the handshake runs on:
//
//	host   -> client : nonceH
//	client -> host   : nonceC || HMAC(secret, "wftp2 client" || nonceH || nonceC || binding)
//	host   -> client : HMAC(secret, "wftp2 host" || nonceH || nonceC || binding)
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
	// BindingLen is the required length of a channel binding.
	BindingLen = sha256.Size
)

// Timeout bounds the whole handshake.
var Timeout = 10 * time.Second

// ErrAuthFailed is returned when the peer cannot prove it knows the secret.
var ErrAuthFailed = errors.New("auth: authentication failed (wrong secret, an out-of-date wftp on one side, or a tampered connection)")

// Conn is what the handshake runs over.
type Conn interface {
	io.ReadWriter
	SetDeadline(time.Time) error
}

func mac(secret []byte, role string, nh, nc, binding []byte) []byte {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte("wftp2 " + role))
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

// Server runs the host side of the handshake over c.
func Server(c Conn, secret, binding []byte) error {
	done, err := begin(c, binding)
	if err != nil {
		return err
	}
	nh := make([]byte, nonceLen)
	if _, err := rand.Read(nh); err != nil {
		return err
	}
	if _, err := c.Write(nh); err != nil {
		return fmt.Errorf("auth: send nonce: %w", err)
	}
	resp := make([]byte, nonceLen+sha256.Size)
	if _, err := io.ReadFull(c, resp); err != nil {
		return fmt.Errorf("auth: read response: %w", err)
	}
	nc, got := resp[:nonceLen], resp[nonceLen:]
	if !hmac.Equal(got, mac(secret, "client", nh, nc, binding)) {
		return ErrAuthFailed
	}
	if _, err := c.Write(mac(secret, "host", nh, nc, binding)); err != nil {
		return fmt.Errorf("auth: send proof: %w", err)
	}
	return done()
}

// Client runs the client side of the handshake over c and verifies the host.
func Client(c Conn, secret, binding []byte) error {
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
	out := append(append([]byte{}, nc...), mac(secret, "client", nh, nc, binding)...)
	if _, err := c.Write(out); err != nil {
		return fmt.Errorf("auth: send response: %w", err)
	}
	proof := make([]byte, sha256.Size)
	if _, err := io.ReadFull(c, proof); err != nil {
		// The host closes the stream without a proof when our MAC was wrong.
		return ErrAuthFailed
	}
	if !hmac.Equal(proof, mac(secret, "host", nh, nc, binding)) {
		return ErrAuthFailed
	}
	return done()
}
