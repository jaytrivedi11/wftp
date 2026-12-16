// Package pairing adds a client device to a host. The client shows a short code
// that changes every minute; the owner of the host types it into "wftp add".
//
// The first half of the code names a meeting point on the signaling server. The
// second half never leaves the two machines: it is the password of a PAKE key
// exchange, so the signaling server can neither read what is exchanged nor put
// itself in the middle. A wrong guess uses the code up.
package pairing

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/schollz/pake/v3"
)

// Lifetime is how long one code is valid.
const Lifetime = 60 * time.Second

// alphabet has 32 characters, without the easily confused 0, O, 1 and I.
const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

const exchangeTimeout = 30 * time.Second

var (
	// ErrWrongCode means the two sides did not use the same code.
	ErrWrongCode = errors.New("the code did not match; use the code the device shows now")
	// ErrNoDevice means no device is showing that code.
	ErrNoDevice = errors.New("no device is showing that code; check it, or wait for the next one")
	ErrCodeUsed = errors.New("code in use")
)

// Grant is what the host gives a device it accepts.
type Grant struct {
	Name             string    `json:"name"`
	Signal           string    `json:"signal"`
	ID               string    `json:"id"`
	Device           string    `json:"device"`
	Secret           string    `json:"secret"`
	STUN             []string  `json:"stun,omitempty"`
	PasswordRequired bool      `json:"password_required"`
	Expires          time.Time `json:"expires,omitzero"`
}

// NewCode returns a random code such as "KF7Q-M2XD".
func NewCode() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b[:4]) + "-" + string(b[4:])
}

// split accepts a code however it was typed.
func split(code string) (room, password string, err error) {
	code = strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(strings.TrimSpace(code)))
	if len(code) != 8 || strings.Trim(code, alphabet) != "" {
		return "", "", errors.New("a code has 8 letters and digits, such as KF7Q-M2XD")
	}
	return code[:4], code[4:], nil
}

func dial(ctx context.Context, signalURL, room, role string) (*websocket.Conn, error) {
	u, err := url.Parse(signalURL)
	if err != nil {
		return nil, fmt.Errorf("parse signal url: %w", err)
	}
	u.Path, u.RawQuery = "/pair", url.Values{"room": {room}, "role": {role}}.Encode()
	d := websocket.Dialer{HandshakeTimeout: 15 * time.Second}
	ws, resp, err := d.DialContext(ctx, u.String(), nil)
	if err != nil {
		if resp != nil {
			switch resp.StatusCode {
			case http.StatusConflict:
				return nil, ErrCodeUsed
			case http.StatusNotFound:
				if role == "host" {
					return nil, ErrNoDevice
				}
				return nil, errors.New("the signaling server is too old to add devices; update it")
			}
		}
		return nil, fmt.Errorf("connect to signaling server: %w", err)
	}
	ws.SetReadLimit(8 << 10)
	return ws, nil
}

// channel is the encrypted link that the key exchange produces. Each nonce is
// used once: the key is new every time.
type channel struct {
	ws   *websocket.Conn
	aead cipher.AEAD
}

func newChannel(ws *websocket.Conn, p *pake.Pake) (channel, error) {
	key, err := p.SessionKey()
	if err != nil {
		return channel{}, err
	}
	sum := sha256.Sum256(append([]byte("wftp pairing v1"), key...))
	block, err := aes.NewCipher(sum[:])
	if err != nil {
		return channel{}, err
	}
	aead, err := cipher.NewGCM(block)
	return channel{ws: ws, aead: aead}, err
}

func nonce(n byte) []byte { return []byte{11: n} }

func (c channel) send(n byte, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.ws.WriteMessage(websocket.BinaryMessage, c.aead.Seal(nil, nonce(n), data, nil))
}

func (c channel) receive(n byte, v any) error {
	_, data, err := c.ws.ReadMessage()
	if err != nil {
		return ErrWrongCode // the other side hangs up when it cannot decrypt
	}
	plain, err := c.aead.Open(nil, nonce(n), data, nil)
	if err != nil {
		return ErrWrongCode
	}
	return json.Unmarshal(plain, v)
}

// Wait is the device side: it waits under code until a host accepts it, or
// until ctx ends. name is how the device introduces itself.
func Wait(ctx context.Context, signalURL, code, name string) (Grant, error) {
	var g Grant
	room, password, err := split(code)
	if err != nil {
		return g, err
	}
	ws, err := dial(ctx, signalURL, room, "client")
	if err != nil {
		return g, err
	}
	defer ws.Close()

	// The code expires only while nobody has answered it.
	var mu sync.Mutex
	answered := false
	stop := context.AfterFunc(ctx, func() {
		mu.Lock()
		defer mu.Unlock()
		if !answered {
			_ = ws.Close()
		}
	})
	defer stop()

	_, hello, err := ws.ReadMessage()
	if err != nil {
		if ctx.Err() != nil {
			return g, ctx.Err()
		}
		return g, fmt.Errorf("signaling connection lost: %w", err)
	}
	mu.Lock()
	answered = true
	mu.Unlock()
	deadline := time.Now().Add(exchangeTimeout)
	_ = ws.SetReadDeadline(deadline)
	_ = ws.SetWriteDeadline(deadline)

	p, err := pake.InitCurve([]byte(password), 1, "p256")
	if err != nil {
		return g, err
	}
	if err := p.Update(hello); err != nil {
		return g, ErrWrongCode
	}
	if err := ws.WriteMessage(websocket.BinaryMessage, p.Bytes()); err != nil {
		return g, err
	}
	ch, err := newChannel(ws, p)
	if err != nil {
		return g, err
	}
	if err := ch.receive(1, &g); err != nil {
		return Grant{}, err
	}
	if err := ch.send(2, name); err != nil {
		return Grant{}, err
	}
	// Keep the grant only if the host really saved this device.
	var saved bool
	if err := ch.receive(3, &saved); err != nil || !saved {
		return Grant{}, errors.New("the host did not save this device")
	}
	return g, nil
}

// Add is the host side: it hands grant to the device showing code. save is
// called with the device's name once the device has proved it knows the code.
func Add(ctx context.Context, signalURL, code string, grant Grant, save func(name string) error) error {
	room, password, err := split(code)
	if err != nil {
		return err
	}
	ws, err := dial(ctx, signalURL, room, "host")
	if err != nil {
		return err
	}
	defer ws.Close()
	deadline := time.Now().Add(exchangeTimeout)
	_ = ws.SetReadDeadline(deadline)
	_ = ws.SetWriteDeadline(deadline)

	p, err := pake.InitCurve([]byte(password), 0, "p256")
	if err != nil {
		return err
	}
	if err := ws.WriteMessage(websocket.BinaryMessage, p.Bytes()); err != nil {
		return err
	}
	_, reply, err := ws.ReadMessage()
	if err != nil || p.Update(reply) != nil {
		return ErrWrongCode
	}
	ch, err := newChannel(ws, p)
	if err != nil {
		return err
	}
	if err := ch.send(1, grant); err != nil {
		return err
	}
	var name string
	if err := ch.receive(2, &name); err != nil {
		return err
	}
	if err := save(name); err != nil {
		return err
	}
	return ch.send(3, true)
}
