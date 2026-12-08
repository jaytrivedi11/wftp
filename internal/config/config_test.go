package config

import (
	"path/filepath"
	"testing"
)

func TestKeyIsCreatedOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "key")
	first, err := LoadOrCreateKey(path, func() string { return "one" })
	if err != nil || first != "one" {
		t.Fatalf("%q, %v", first, err)
	}
	again, err := LoadOrCreateKey(path, func() string { return "two" })
	if err != nil || again != "one" {
		t.Fatalf("%q, %v", again, err)
	}
}

func TestTemplatesRoundTrip(t *testing.T) {
	dir := t.TempDir()
	hp := filepath.Join(dir, "sub", "host.toml")
	if err := WriteHostTemplate(hp, Host{Secret: "s3"}); err != nil {
		t.Fatal(err)
	}
	if err := WriteHostTemplate(hp, Host{Secret: "x"}); err == nil {
		t.Fatal("expected refusal to overwrite")
	}
	h, err := LoadHost(hp)
	if err != nil || h.Secret != "s3" || h.Signal != DefaultSignal || h.ID == "" || h.Root == "" {
		t.Fatalf("host = %+v, %v", h, err)
	}
	cp := filepath.Join(dir, "client.toml")
	if err := WriteClientTemplate(cp, "s3", "box"); err != nil {
		t.Fatal(err)
	}
	c, err := LoadClient(cp)
	if err != nil || c.Secret != "s3" || c.Host != "box" || c.Listen != "127.0.0.1:2222" {
		t.Fatalf("client = %+v, %v", c, err)
	}
	if m, err := LoadClient(filepath.Join(dir, "missing.toml")); err != nil || m.Secret != "" {
		t.Fatalf("missing file should be zero value, got %+v, %v", m, err)
	}
}
