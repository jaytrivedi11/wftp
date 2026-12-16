// Package devices is the host's list of client devices that may connect.
package devices

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"wftp/internal/auth"
)

// Max bounds the list, whose tokens are all sent to the signaling server.
const Max = 64

// Device is one client allowed to connect.
type Device struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Secret is shared with the device only.
	Secret string `json:"secret"`
	// Key is what the handshake checks: made from the secret and, when one is
	// set, the password. The password itself is not stored.
	Key      []byte    `json:"key"`
	Password bool      `json:"password"`
	Added    time.Time `json:"added"`
	// Expires is when access ends; zero means never.
	Expires time.Time `json:"expires,omitzero"`
	// Ports on the host's machine the device may reach; none by default.
	Ports []int `json:"ports,omitempty"`
}

// New returns a device with fresh credentials and no password or expiry.
func New() Device {
	id, secret := make([]byte, auth.IDLen/2), make([]byte, 32)
	_, _ = rand.Read(id)
	_, _ = rand.Read(secret)
	d := Device{ID: hex.EncodeToString(id), Secret: base64.RawURLEncoding.EncodeToString(secret), Added: time.Now()}
	d.SetPassword("")
	return d
}

// SetPassword changes the password; empty removes it.
func (d *Device) SetPassword(password string) {
	d.Password = password != ""
	d.Key = auth.Key(d.Secret, password)
}

// Active reports whether the device may connect at now.
func (d Device) Active(now time.Time) bool {
	return d.Expires.IsZero() || now.Before(d.Expires)
}

// Load reads the list; a missing file is an empty list.
func Load(path string) ([]Device, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var list []Device
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("device list %s is damaged", path)
	}
	return list, nil
}

// Save replaces the list.
func Save(path string, list []Device) error {
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".devices-*") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // no-op once renamed
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// Find returns the index of the device with this ID or name, or -1.
func Find(list []Device, key string) int {
	for i, d := range list {
		if d.ID == key || strings.EqualFold(d.Name, key) {
			return i
		}
	}
	return -1
}
