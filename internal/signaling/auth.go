package signaling

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/url"
	"strings"
)

// Signaling authentication:
//
//   - A host owns its ID through a private key that only it holds. The first
//     registration of an ID claims it.
//   - A client proves it belongs to a host with an access token derived from
//     the shared secret. The token does not reveal a random secret, and it is
//     not enough to pass the end-to-end handshake.
//
// Tokens are bearer credentials: use wss:// so they cannot be read in transit.

const (
	headerAccess       = "X-Wftp-Access"
	headerRegistration = "X-Wftp-Registration"
)

// Auth is how a peer identifies itself to the signaling server.
type Auth struct {
	// Host is the ID of the host a client wants. Empty when registering as a
	// host.
	Host string
	// HostKey proves ownership of a host ID (hosts only).
	HostKey string
	// AccessToken is what clients of a host present; a host sends it so the
	// server knows what to accept.
	AccessToken string
	// RegistrationToken is needed to claim a new ID on a restricted server.
	RegistrationToken string
}

// AccessToken derives the signaling token from the shared secret.
func AccessToken(secret string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte("wftp signaling access v1"))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// NewKey returns a random key for a host to own its ID with.
func NewKey() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails (crypto/rand)
	return base64.RawURLEncoding.EncodeToString(b)
}

// request adds the credentials to a request for the peer called id.
func (a Auth) request(id string) (url.Values, http.Header) {
	q := url.Values{"id": {id}}
	h := http.Header{}
	if a.Host != "" {
		q.Set("host", a.Host)
		h.Set("Authorization", "Bearer "+a.AccessToken)
		return q, h
	}
	h.Set("Authorization", "Bearer "+a.HostKey)
	h.Set(headerAccess, a.AccessToken)
	if a.RegistrationToken != "" {
		h.Set(headerRegistration, a.RegistrationToken)
	}
	return q, h
}

func bearer(r *http.Request) string {
	t, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return t
}
