package signaling

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	writeWait  = 10 * time.Second
	pongWait   = 60 * time.Second
	pingPeriod = 25 * time.Second
)

type peer struct {
	id string
	// host is the ID a client authenticated for; empty for hosts.
	host string
	ws   *websocket.Conn
	send chan []byte
}

// Server routes signaling messages between hosts and their clients.
type Server struct {
	// TURN, when set before serving, is offered to peers on /ice.
	TURN TURN
	// RegistrationToken, when set, is required to claim a new host ID.
	RegistrationToken string

	log      *slog.Logger
	upgrader websocket.Upgrader

	registry *registry

	// Hosts and clients have separate namespaces, so a client can never take
	// a host's place.
	mu      sync.RWMutex
	hosts   map[string]*peer
	clients map[string]*peer
	// rooms are devices waiting to be added, by the first half of their code.
	rooms map[string]*room
}

// UseRegistry keeps host ID claims in the file at path, so that they survive
// restarts. Call it before serving.
func (s *Server) UseRegistry(path string) error {
	r, err := openRegistry(path)
	if err != nil {
		return err
	}
	s.registry = r
	return nil
}

// NewServer creates a signaling server that keeps claims in memory.
func NewServer(log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{
		log:      log,
		registry: &registry{hosts: map[string]record{}},
		hosts:    make(map[string]*peer),
		clients:  make(map[string]*peer),
		rooms:    make(map[string]*room),
		upgrader: websocket.Upgrader{
			ReadBufferSize:  4096,
			WriteBufferSize: 4096,
			// Peers are native programs, not browsers; there is no origin to check.
			CheckOrigin: func(*http.Request) bool { return true },
		},
	}
}

// Handler returns the HTTP handler exposing /ws, /ice, /pair and /healthz.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", s.handleWS)
	mux.HandleFunc("/ice", s.handleICE)
	mux.HandleFunc("/pair", s.handlePair)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	return mux
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" || len(id) > MaxIDLength {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	host := r.URL.Query().Get("host")
	if err := s.authenticate(r, id, host); err != nil {
		s.log.Warn("refused", "id", id, "host", host, "remote", r.RemoteAddr, "err", err)
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	if s.connected(id, host) {
		http.Error(w, "id already connected", http.StatusConflict)
		return
	}
	ws, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	p := &peer{id: id, host: host, ws: ws, send: make(chan []byte, 64)}
	if !s.register(p) {
		_ = ws.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "id already connected"),
			time.Now().Add(writeWait))
		_ = ws.Close()
		return
	}
	s.log.Info("peer connected", "id", id, "remote", r.RemoteAddr)
	go s.writePump(p)
	s.readPump(p)
	s.unregister(p)
	s.log.Info("peer disconnected", "id", id)
}

// authenticate checks a connection as host id (host == "") or as client id of
// host, claiming a host ID on first use.
func (s *Server) authenticate(r *http.Request, id, host string) error {
	if host != "" {
		// One message for an unknown host and a wrong secret: no probing.
		if !s.registry.allows(host, bearer(r)) {
			return errors.New("wrong host ID or secret, or the host has not registered yet")
		}
		return nil
	}
	mayCreate := s.RegistrationToken == "" || same(r.Header.Get(headerRegistration), s.RegistrationToken)
	return s.registry.claim(id, bearer(r), r.Header.Get(headerAccess), mayCreate)
}

// table is the namespace for a peer. s.mu must be held.
func (s *Server) table(host string) map[string]*peer {
	if host == "" {
		return s.hosts
	}
	return s.clients
}

func (s *Server) connected(id, host string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.table(host)[id] != nil
}

func (s *Server) register(p *peer) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.table(p.host)
	if _, ok := t[p.id]; ok {
		return false
	}
	t[p.id] = p
	return true
}

func (s *Server) unregister(p *peer) {
	s.mu.Lock()
	if t := s.table(p.host); t[p.id] == p {
		delete(t, p.id)
	}
	s.mu.Unlock()
	close(p.send)
}

func (s *Server) readPump(p *peer) {
	p.ws.SetReadLimit(MaxMessageSize)
	_ = p.ws.SetReadDeadline(time.Now().Add(pongWait))
	p.ws.SetPongHandler(func(string) error {
		return p.ws.SetReadDeadline(time.Now().Add(pongWait))
	})
	for {
		var msg Message
		if err := p.ws.ReadJSON(&msg); err != nil {
			return
		}
		_ = p.ws.SetReadDeadline(time.Now().Add(pongWait))
		msg.From = p.id // never trust the sender-provided value
		s.route(p, msg)
	}
}

func (s *Server) route(from *peer, msg Message) {
	// A client may only talk to its host, and a host only to its clients.
	var target *peer
	s.mu.RLock()
	if from.host != "" {
		if msg.To == from.host {
			target = s.hosts[msg.To]
		}
	} else if c := s.clients[msg.To]; c != nil && c.host == from.id {
		target = c
	}
	s.mu.RUnlock()
	if target == nil {
		s.reply(from, Message{
			Type:    TypeError,
			Session: msg.Session,
			Payload: mustJSON("peer not found: " + msg.To),
		})
		return
	}
	s.enqueue(target, msg)
}

func (s *Server) reply(p *peer, msg Message) { s.enqueue(p, msg) }

func (s *Server) enqueue(p *peer, msg Message) {
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	defer func() { _ = recover() }() // p.send may have been closed concurrently
	select {
	case p.send <- data:
	default:
		s.log.Warn("send queue full, dropping message", "to", p.id, "type", msg.Type)
	}
}

func (s *Server) writePump(p *peer) {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		_ = p.ws.Close()
	}()
	for {
		select {
		case data, ok := <-p.send:
			_ = p.ws.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				_ = p.ws.WriteMessage(websocket.CloseMessage, nil)
				return
			}
			if err := p.ws.WriteMessage(websocket.TextMessage, data); err != nil {
				return
			}
		case <-ticker.C:
			_ = p.ws.SetWriteDeadline(time.Now().Add(writeWait))
			if err := p.ws.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}
