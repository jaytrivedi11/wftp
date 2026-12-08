package signaling

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// DefaultTURNTTL is how long issued TURN credentials stay valid.
const DefaultTURNTTL = time.Hour

// ICEServer is a STUN or TURN server a peer should use.
type ICEServer struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

type iceResponse struct {
	ICEServers []ICEServer `json:"iceServers"`
}

// TURN describes a TURN server (such as coturn with use-auth-secret) that this
// signaling server hands out short-lived credentials for.
type TURN struct {
	// Address is host:port of the TURN server, as peers reach it.
	Address string
	// Secret is shared with the TURN server. It never leaves this process.
	Secret string
	TTL    time.Duration
}

// servers returns the ICE servers for one peer, with fresh credentials.
func (t TURN) servers(userID string, now time.Time) []ICEServer {
	ttl := t.TTL
	if ttl <= 0 {
		ttl = DefaultTURNTTL
	}
	// The "TURN REST API" scheme: the username carries the expiry time and
	// the password is its HMAC.
	username := fmt.Sprintf("%d:%s", now.Add(ttl).Unix(), userID)
	mac := hmac.New(sha1.New, []byte(t.Secret))
	mac.Write([]byte(username))
	return []ICEServer{
		{URLs: []string{"stun:" + t.Address}},
		{
			URLs:       []string{"turn:" + t.Address + "?transport=udp", "turn:" + t.Address + "?transport=tcp"},
			Username:   username,
			Credential: base64.StdEncoding.EncodeToString(mac.Sum(nil)),
		},
	}
}

func (s *Server) handleICE(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" || len(id) > MaxIDLength {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	// Only peers that could also signal get relay credentials. Asking never
	// claims an ID.
	var ok bool
	if host := r.URL.Query().Get("host"); host != "" {
		ok = s.registry.allows(host, bearer(r))
	} else {
		ok = s.registry.owns(id, bearer(r))
	}
	if !ok {
		http.Error(w, "not authorized", http.StatusForbidden)
		return
	}
	resp := iceResponse{ICEServers: []ICEServer{}}
	if s.TURN.Address != "" && s.TURN.Secret != "" {
		resp.ICEServers = s.TURN.servers(id, time.Now())
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(resp)
}

// FetchICE asks the signaling server at baseURL (ws:// or wss://) which ICE
// servers to use. A server without TURN returns none.
func FetchICE(ctx context.Context, baseURL, id string, auth Auth) ([]ICEServer, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("parse signal url: %w", err)
	}
	switch u.Scheme {
	case "ws":
		u.Scheme = "http"
	case "wss":
		u.Scheme = "https"
	}
	q, header := auth.request(id)
	u.Path = "/ice"
	u.RawQuery = q.Encode()

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header = header
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch ICE servers: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return nil, nil // an older signaling server
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch ICE servers: %s", res.Status)
	}
	var body iceResponse
	if err := json.NewDecoder(io.LimitReader(res.Body, MaxMessageSize)).Decode(&body); err != nil {
		return nil, fmt.Errorf("fetch ICE servers: %w", err)
	}
	return body.ICEServers, nil
}
