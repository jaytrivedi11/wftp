// Package signaling implements the tiny rendezvous protocol that lets two
// peers exchange WebRTC offers, answers and ICE candidates. It never sees
// file data.
package signaling

import "encoding/json"

// Type identifies the kind of signaling message.
type Type string

const (
	TypeOffer     Type = "offer"
	TypeAnswer    Type = "answer"
	TypeCandidate Type = "candidate"
	TypeError     Type = "error"
)

// Message is the envelope relayed between peers. The server overwrites From
// with the authenticated connection ID so peers cannot spoof each other.
type Message struct {
	Type    Type            `json:"type"`
	From    string          `json:"from,omitempty"`
	To      string          `json:"to,omitempty"`
	Session string          `json:"session,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

const (
	// MaxIDLength bounds peer IDs.
	MaxIDLength = 128
	// MaxMessageSize bounds a single signaling frame.
	MaxMessageSize = 64 * 1024
)
