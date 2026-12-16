package signaling

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// maxHosts bounds the registry so that it cannot be grown without limit.
const maxHosts = 10000

// minToken rejects credentials too short to be one of ours.
const minToken = 32

// maxAccess bounds the access tokens of one host.
const maxAccess = 64

var (
	errBadCredentials = errors.New("missing or malformed credentials")
	errNotOwner       = errors.New("this host ID belongs to another key")
	errRegistration   = errors.New("registering a new host needs a valid registration token")
	errFull           = errors.New("the server accepts no more hosts")
)

// record stores hashes only, so reading the file does not yield credentials.
type record struct {
	Owner  string `json:"owner"`
	Access string `json:"access"`
}

type registry struct {
	mu    sync.Mutex
	path  string // "" keeps claims in memory only
	hosts map[string]record
}

func hash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func same(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

func openRegistry(path string) (*registry, error) {
	r := &registry{path: path, hosts: map[string]record{}}
	if path == "" {
		return r, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	// Refuse to start rather than forget who owns which ID.
	if err := json.Unmarshal(data, &r.hosts); err != nil || r.hosts == nil {
		return nil, fmt.Errorf("registry %s is damaged: %v", path, err)
	}
	return r, nil
}

// claim registers id for ownerKey, or checks that ownerKey already owns it.
// The owner may change the access token. mayCreate is false when the caller
// lacks the registration token.
func (r *registry) claim(id, ownerKey, access string, mayCreate bool) error {
	// access is one token per device, separated by commas.
	var hashes []string
	for _, token := range strings.Split(access, ",") {
		if len(token) < minToken {
			return errBadCredentials
		}
		hashes = append(hashes, hash(token))
	}
	if len(ownerKey) < minToken || len(hashes) > maxAccess {
		return errBadCredentials
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	old, exists := r.hosts[id]
	next := record{Owner: hash(ownerKey), Access: strings.Join(hashes, ",")}
	switch {
	case exists && !same(old.Owner, next.Owner):
		return errNotOwner
	case exists && old == next:
		return nil
	case !exists && !mayCreate:
		return errRegistration
	case !exists && len(r.hosts) >= maxHosts:
		return errFull
	}
	r.hosts[id] = next
	if err := r.save(); err != nil {
		if exists {
			r.hosts[id] = old
		} else {
			delete(r.hosts, id)
		}
		return fmt.Errorf("save registry: %w", err)
	}
	return nil
}

func (r *registry) owns(id, ownerKey string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.hosts[id]
	return ok && same(rec.Owner, hash(ownerKey))
}

func (r *registry) allows(id, access string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.hosts[id]
	if !ok {
		return false
	}
	want, found := hash(access), false
	for _, h := range strings.Split(rec.Access, ",") {
		found = same(h, want) || found
	}
	return found
}

// save writes the file aside and swaps it in. r.mu must be held.
func (r *registry) save() error {
	if r.path == "" {
		return nil
	}
	data, err := json.MarshalIndent(r.hosts, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(r.path), ".hosts-*") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // no-op once renamed
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), r.path)
}
