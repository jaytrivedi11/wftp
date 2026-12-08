package signaling

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// Conn is a client connection to a signaling server.
type Conn struct {
	ws      *websocket.Conn
	writeMu sync.Mutex
}

// Dial connects to the signaling server at baseURL (ws:// or wss://) as id.
func Dial(ctx context.Context, baseURL, id string, auth Auth) (*Conn, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("parse signal url: %w", err)
	}
	q, header := auth.request(id)
	u.Path = "/ws"
	u.RawQuery = q.Encode()

	d := websocket.Dialer{HandshakeTimeout: 15 * time.Second}
	ws, resp, err := d.DialContext(ctx, u.String(), header)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusConflict {
			return nil, fmt.Errorf("signaling: id %q is already connected", id)
		}
		if resp != nil && resp.StatusCode == http.StatusForbidden {
			reason, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
			return nil, fmt.Errorf("signaling refused: %s", strings.TrimSpace(string(reason)))
		}
		return nil, fmt.Errorf("signaling dial: %w", err)
	}
	ws.SetReadLimit(MaxMessageSize)
	_ = ws.SetReadDeadline(time.Now().Add(pongWait))
	// The server pings regularly; every ping or pong extends the deadline.
	ws.SetPingHandler(func(data string) error {
		_ = ws.SetReadDeadline(time.Now().Add(pongWait))
		return ws.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(writeWait))
	})
	return &Conn{ws: ws}, nil
}

// Send writes a message to the server.
func (c *Conn) Send(m Message) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(writeWait))
	return c.ws.WriteJSON(m)
}

// Receive blocks until the next message arrives or the connection fails.
func (c *Conn) Receive() (Message, error) {
	var m Message
	err := c.ws.ReadJSON(&m)
	if err == nil {
		_ = c.ws.SetReadDeadline(time.Now().Add(pongWait))
	}
	return m, err
}

// Close closes the connection.
func (c *Conn) Close() error { return c.ws.Close() }
