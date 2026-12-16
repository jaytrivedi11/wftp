package signaling

import (
	"net/http"
	"time"

	"github.com/gorilla/websocket"
)

// /pair joins a device showing a code with the host that was given the code,
// and copies messages between them. The messages are end-to-end encrypted.

const (
	// A little longer than a code lives, so the device gives up first.
	roomTTL  = 70 * time.Second
	maxRooms = 1000
	maxPair  = 8 << 10
)

type room struct{ host chan *websocket.Conn }

func (s *Server) handlePair(w http.ResponseWriter, r *http.Request) {
	name, role := r.URL.Query().Get("room"), r.URL.Query().Get("role")
	if len(name) != 4 || (role != "client" && role != "host") {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	if role == "host" {
		s.joinRoom(w, r, name)
		return
	}

	rm := &room{host: make(chan *websocket.Conn, 1)}
	s.mu.Lock()
	_, taken := s.rooms[name]
	if taken || len(s.rooms) >= maxRooms {
		s.mu.Unlock()
		http.Error(w, "code in use", http.StatusConflict)
		return
	}
	s.rooms[name] = rm
	s.mu.Unlock()
	leave := func() {
		s.mu.Lock()
		if s.rooms[name] == rm {
			delete(s.rooms, name)
		}
		s.mu.Unlock()
	}
	defer leave()

	client, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer client.Close()
	client.SetReadLimit(maxPair)
	fromClient := make(chan []byte)
	done := make(chan struct{})
	defer close(done)
	go func() {
		defer close(fromClient)
		for {
			_, data, err := client.ReadMessage()
			if err != nil {
				return
			}
			select {
			case fromClient <- data:
			case <-done:
				return
			}
		}
	}()

	var host *websocket.Conn
	select {
	case host = <-rm.host:
	case <-fromClient: // gone, or speaking out of turn
		return
	case <-time.After(roomTTL):
		return
	}
	defer host.Close()
	go func() {
		for data := range fromClient {
			_ = host.SetWriteDeadline(time.Now().Add(writeWait))
			if host.WriteMessage(websocket.BinaryMessage, data) != nil {
				break
			}
		}
		_ = host.Close()
	}()
	for {
		_, data, err := host.ReadMessage()
		if err != nil {
			return
		}
		_ = client.SetWriteDeadline(time.Now().Add(writeWait))
		if client.WriteMessage(websocket.BinaryMessage, data) != nil {
			return
		}
	}
}

// joinRoom takes the room: a code can be tried only once.
func (s *Server) joinRoom(w http.ResponseWriter, r *http.Request, name string) {
	s.mu.Lock()
	rm := s.rooms[name]
	delete(s.rooms, name)
	s.mu.Unlock()
	if rm == nil {
		http.Error(w, "no such code", http.StatusNotFound)
		return
	}
	host, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	host.SetReadLimit(maxPair)
	_ = host.SetReadDeadline(time.Now().Add(30 * time.Second))
	rm.host <- host // the device's handler now owns the connection
}
