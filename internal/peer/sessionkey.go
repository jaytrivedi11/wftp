package peer

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"fmt"

	"github.com/pion/webrtc/v4"

	"wftp/internal/signaling"
)

// sessionConfig is rtcConfig with a key pair made for one connection only.
//
// The private key stays in memory: it is never written to disk or sent, and it
// is dropped with the connection. The fingerprint of the public certificate
// goes to the other side in the SDP, through signaling. DTLS then agrees fresh
// encryption keys (ECDHE), so recorded traffic cannot be decrypted later. The
// shared-secret handshake is bound to both certificates, which is what stops a
// signaling server from putting its own key in the middle.
func (c Config) sessionConfig(offered []signaling.ICEServer) (webrtc.Configuration, error) {
	cfg := c.rtcConfig(offered)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return cfg, fmt.Errorf("peer: session key: %w", err)
	}
	cert, err := webrtc.GenerateCertificate(key)
	if err != nil {
		return cfg, fmt.Errorf("peer: session certificate: %w", err)
	}
	cfg.Certificates = []webrtc.Certificate{*cert}
	prints, err := cert.GetFingerprints()
	if err != nil {
		return cfg, fmt.Errorf("peer: session fingerprint: %w", err)
	}
	c.logger().Info("new session key", "fingerprint", prints[0].Value)
	return cfg, nil
}
