// Package config loads the per-role TOML config files so a user can set the
// signaling server, secret and so on once and just run the binaries.
package config

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/BurntSushi/toml"
)

// DefaultSignal is the signaling server used until another is set: one on
// this machine, such as "wftp server start".
const DefaultSignal = "ws://127.0.0.1:8070"

// Placeholder is the secret value in an un-edited client template.
const Placeholder = "CHANGE_ME"

// Host is the configuration for sharing a folder (host.toml).
type Host struct {
	Signal string   `toml:"signal"`
	STUN   []string `toml:"stun"`
	// Secret was the one shared by all clients. It is no longer used, and is
	// still read so that older config files load.
	Secret   string `toml:"secret"`
	ID       string `toml:"id"`
	Root     string `toml:"root"`
	ReadOnly bool   `toml:"read_only"`
	// RegistrationToken is only needed on a signaling server that requires it.
	RegistrationToken string `toml:"registration_token"`
}

// Client is the wftp configuration (client.toml). The desktop app reads it too.
type Client struct {
	Signal string   `toml:"signal"`
	STUN   []string `toml:"stun"`
	Secret string   `toml:"secret"`
	Host   string   `toml:"host"`
	Listen string   `toml:"listen"`
	// Device is this device's ID on that host.
	Device           string `toml:"device"`
	PasswordRequired bool   `toml:"password_required"`
}

// Dir returns the directory holding all wftp config and keys:
// $XDG_CONFIG_HOME/wftp or ~/.config/wftp (%AppData%\wftp on Windows).
func Dir() (string, error) {
	if runtime.GOOS == "windows" {
		d, err := os.UserConfigDir()
		return filepath.Join(d, "wftp"), err
	}
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		return filepath.Join(x, "wftp"), nil
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(h, ".config", "wftp"), nil
}

// Path returns the config file path: explicit if given, else Dir()/name.
func Path(explicit, name string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	d, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, name), nil
}

func load(path string, v any) error {
	if _, err := toml.DecodeFile(path, v); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read config %s: %w", path, err)
	}
	return nil
}

// LoadHost reads a host config; a missing file yields the zero value. Unknown
// settings are an error: a misspelled read_only must not leave a share writable.
func LoadHost(path string) (Host, error) {
	var h Host
	meta, err := toml.DecodeFile(path, &h)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return h, nil
	case err != nil:
		return h, fmt.Errorf("read config %s: %w", path, err)
	case len(meta.Undecoded()) > 0:
		return h, fmt.Errorf("config %s: unknown setting %q", path, meta.Undecoded()[0].String())
	}
	return h, nil
}

// LoadClient reads a client config; a missing file yields the zero value.
func LoadClient(path string) (Client, error) {
	var c Client
	return c, load(path, &c)
}

// LoadOrCreateKey returns the key stored at path, creating it with generate
// the first time.
func LoadOrCreateKey(path string, generate func() string) (string, error) {
	key := generate()
	err := writeNew(path, key+"\n")
	if err == nil {
		return key, nil
	}
	data, rerr := os.ReadFile(path)
	if rerr != nil {
		return "", err
	}
	if key = strings.TrimSpace(string(data)); key == "" {
		return "", fmt.Errorf("%s is empty; delete it to make a new key", path)
	}
	return key, nil
}

// NewSecret returns a random shared secret.
func NewSecret() string {
	b := make([]byte, 18)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// NewHostID returns an ID based on the machine name, with a random suffix so
// that two machines with the same name do not collide on a signaling server.
func NewHostID() string {
	name, _ := os.Hostname()
	if name == "" {
		name = "host"
	}
	if len(name) > 64 {
		name = name[:64]
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return name + "-" + hex.EncodeToString(b)
}

// DefaultRoot is the folder shared when none is chosen.
func DefaultRoot() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "wftp-share")
}

// WriteHostTemplate creates a host config (never overwriting). Empty Signal,
// ID and Root fields get defaults.
func WriteHostTemplate(path string, h Host) error {
	if h.Signal == "" {
		h.Signal = DefaultSignal
	}
	if h.ID == "" {
		h.ID = NewHostID()
	}
	if h.Root == "" {
		h.Root = DefaultRoot()
	}
	body := fmt.Sprintf(`# wftp host configuration: the folder this machine shares.

# Signaling server both sides use to find each other.
signal = %q

# ID the client connects to. Must be unique on the signaling server.
id = %q

# Directory to share.
root = %q

# Only for signaling servers that restrict who may register a host.
registration_token = %q

# Set true to forbid uploads/edits/deletes.
read_only = %t

# Extra STUN servers (optional). TURN is provided by the signaling server.
# stun = ["stun:stun.l.google.com:19302"]
`, h.Signal, h.ID, h.Root, h.RegistrationToken, h.ReadOnly)
	return writeNew(path, body)
}

// WriteClientTemplate creates a client config (never overwriting).
func WriteClientTemplate(path, secret, host string) error {
	if secret == "" {
		secret = Placeholder
	}
	if host == "" {
		host = "my-host"
	}
	body := fmt.Sprintf(`# wftp (client) configuration. Also used by the desktop app.

# Signaling server both sides use to find each other.
signal = %q

# Secret of this device. "wftp client add" fills it in.
secret = %q

# ID of the host to connect to (the "id" in the host's config).
host = %q

# Local SFTP address the gateway listens on. The desktop app and any
# SFTP client (Cyberduck, sftp) connect here; password = the secret above.
listen = "127.0.0.1:2222"

# stun = ["stun:stun.l.google.com:19302"]
`, DefaultSignal, secret, host)
	return writeNew(path, body)
}

func writeNew(path, body string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%s already exists; edit it or delete it first", path)
		}
		return err
	}
	defer f.Close()
	_, err = f.WriteString(body)
	return err
}
