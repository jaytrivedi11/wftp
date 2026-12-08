package peer

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/pion/webrtc/v4"
)

// channelBinding hashes the two DTLS certificates in use on pc, client first,
// so that both ends of one direct connection get the same value. It uses the
// certificate the other side actually presented, not what signaling claimed.
func channelBinding(pc *webrtc.PeerConnection, isHost bool) ([]byte, error) {
	dtls := pc.SCTP().Transport()
	remoteCert := dtls.GetRemoteCertificate()
	if len(remoteCert) == 0 {
		return nil, errors.New("peer: no remote certificate")
	}
	remote := sha256.Sum256(remoteCert)

	params, err := dtls.GetLocalParameters()
	if err != nil {
		return nil, fmt.Errorf("peer: local certificate: %w", err)
	}
	var local []byte
	for _, f := range params.Fingerprints {
		if strings.EqualFold(f.Algorithm, "sha-256") {
			local, err = hex.DecodeString(strings.ReplaceAll(f.Value, ":", ""))
			if err != nil {
				return nil, fmt.Errorf("peer: local fingerprint: %w", err)
			}
			break
		}
	}
	if len(local) != sha256.Size {
		return nil, errors.New("peer: no local fingerprint")
	}

	client, host := local, remote[:]
	if isHost {
		client, host = remote[:], local
	}
	h := sha256.New()
	h.Write([]byte("wftp dtls binding"))
	h.Write(client)
	h.Write(host)
	return h.Sum(nil), nil
}
