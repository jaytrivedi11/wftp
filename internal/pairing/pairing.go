// Package pairing encodes everything a client needs to reach one host into a
// single string the user can copy from the host and paste into the app.
//
// The code contains the shared secret: treat it like a password.
package pairing

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
)

// Prefix identifies a pairing code and its format version.
const Prefix = "wftp1:"

// Info is the content of a pairing code. The desktop app decodes the same JSON.
type Info struct {
	Name   string   `json:"name"`
	Signal string   `json:"signal"`
	ID     string   `json:"id"`
	Secret string   `json:"secret"`
	STUN   []string `json:"stun,omitempty"`
}

// Encode returns the pairing code for i.
func Encode(i Info) string {
	b, _ := json.Marshal(i) // only strings: cannot fail
	return Prefix + base64.RawURLEncoding.EncodeToString(b)
}

// Decode parses a pairing code.
func Decode(code string) (Info, error) {
	var i Info
	rest, ok := strings.CutPrefix(strings.TrimSpace(code), Prefix)
	if !ok {
		return i, errors.New("not a wftp pairing code")
	}
	b, err := base64.RawURLEncoding.DecodeString(rest)
	if err != nil || json.Unmarshal(b, &i) != nil || i.Signal == "" || i.ID == "" || i.Secret == "" {
		return Info{}, errors.New("pairing code is damaged or incomplete")
	}
	return i, nil
}
