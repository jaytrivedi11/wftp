package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"wftp/internal/config"
	"wftp/internal/pairing"
)

func TestSetValueKeepsTheRest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host.toml")
	if err := config.WriteHostTemplate(path, config.Host{Secret: "s", ID: "box", Root: "/a"}); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{"root": `/b "c" $1`, "read_only": "true", "stun": "stun:a:1, stun:b:2"} {
		if err := setValue("host", path, key, value); err != nil {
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
		if setValue("host", path, key, value) == nil {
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

func TestPairThenChangePort(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client.toml")
	code := pairing.Encode(pairing.Info{Signal: "ws://s:9000", ID: "box", Secret: "0123456789abcdef"})
	if err := pairClient(path, code[:10]+"\n  "+code[10:]); err != nil {
		t.Fatal(err)
	}
	if err := setValue("client", path, "port", "2300"); err != nil {
		t.Fatal(err)
	}
	c, err := config.LoadClient(path)
	if err != nil || c.Signal != "ws://s:9000" || c.Host != "box" || c.Secret != "0123456789abcdef" || c.Listen != "127.0.0.1:2300" {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestServerSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.toml")
	if err := createServer(path); err != nil {
		t.Fatal(err)
	}
	if err := setValue("server", path, "port", "9000"); err != nil {
		t.Fatal(err)
	}
	if c, err := config.LoadServer(path); err != nil || c.Port != 9000 {
		t.Fatalf("%+v %v", c, err)
	}
	for _, bad := range [][2]string{{"port", "0"}, {"port", "abc"}, {"root", "/"}} {
		if setValue("server", path, bad[0], bad[1]) == nil {
			t.Error("accepted", bad)
		}
	}
}
