package config

import (
	"errors"
	"fmt"
	"os"

	"github.com/BurntSushi/toml"
)

// DefaultPort is the signaling server's usual port.
const DefaultPort = 8070

// Server is the configuration of "wftp server" (server.toml).
type Server struct {
	Port    int    `toml:"port"`
	Address string `toml:"address"`
	// RegistrationToken, when set, is needed to register a new host.
	RegistrationToken string `toml:"registration_token"`
	TURNServer        string `toml:"turn_server"`
	TURNSecret        string `toml:"turn_secret"`
}

// LoadServer reads a server config; a missing file yields the zero value.
// Unknown settings are an error, so a misspelled token is not ignored.
func LoadServer(path string) (Server, error) {
	var s Server
	meta, err := toml.DecodeFile(path, &s)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return s, nil
	case err != nil:
		return s, fmt.Errorf("read config %s: %w", path, err)
	case len(meta.Undecoded()) > 0:
		return s, fmt.Errorf("config %s: unknown setting %q", path, meta.Undecoded()[0].String())
	}
	return s, nil
}

// WriteServerTemplate creates a server config (never overwriting).
func WriteServerTemplate(path string) error {
	return writeNew(path, fmt.Sprintf(`# wftp signaling server.

port = %d

# Network address to listen on. Empty means all of them; "127.0.0.1" means
# this machine only.
address = ""

# Set a long random value to restrict who may register a host.
registration_token = ""

# Optional TURN relay, for networks that cannot connect directly.
turn_server = ""
turn_secret = ""
`, DefaultPort))
}
