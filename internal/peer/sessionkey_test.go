package peer

import (
	"io"
	"log/slog"
	"testing"
)

func TestEverySessionGetsItsOwnKey(t *testing.T) {
	c := Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	seen := map[string]bool{}
	for range 3 {
		cfg, err := c.sessionConfig(nil)
		if err != nil || len(cfg.Certificates) != 1 {
			t.Fatal(cfg.Certificates, err)
		}
		prints, err := cfg.Certificates[0].GetFingerprints()
		if err != nil || seen[prints[0].Value] {
			t.Fatal("key was reused", err)
		}
		seen[prints[0].Value] = true
	}
}
