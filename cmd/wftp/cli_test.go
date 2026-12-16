package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"wftp/internal/config"
)

func TestSetValueKeepsTheRest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host.toml")
	if err := config.WriteHostTemplate(path, config.Host{Secret: "s", ID: "box", Root: "/a"}); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{"root": `/b "c" $1`, "read_only": "true", "stun": "stun:a:1, stun:b:2"} {
		if err := setValue(path, key, value); err != nil {
			t.Fatal(key, err)
		}
	}
	h, err := config.LoadHost(path)
	if err != nil {
		t.Fatal(err)
	}
	if h.Root != `/b "c" $1` || !h.ReadOnly || len(h.STUN) != 2 || h.Secret != "s" || h.ID != "box" {
		t.Fatalf("%+v", h)
	}
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), "# Directory to share.") {
		t.Fatal("comments were lost")
	}
	for key, value := range map[string]string{"readonly": "true", "read_only": "yes please", "signal": "http://x", "root": ""} {
		if setValue(path, key, value) == nil {
			t.Errorf("accepted %s=%q", key, value)
		}
	}
}

func TestOptionsAfterArguments(t *testing.T) {
	fs := newFlags("start")
	ro := fs.Bool("read-only", false, "")
	plain, err := parse(fs, []string{"/srv", "--read-only"}, 1)
	if err != nil || !*ro || len(plain) != 1 || plain[0] != "/srv" {
		t.Fatal(plain, *ro, err)
	}
	if _, err := parse(newFlags("stop"), []string{"now"}, 0); err == nil {
		t.Fatal("accepted a stray argument")
	}
}

func TestMisspelledSettingIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host.toml")
	if err := os.WriteFile(path, []byte("readonly = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.LoadHost(path); err == nil || !strings.Contains(err.Error(), "readonly") {
		t.Fatal(err)
	}
}
