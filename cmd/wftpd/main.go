// Command wftpd is the host agent: it shares a directory over SFTP-on-WebRTC.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"wftp/internal/agent"
	"wftp/internal/config"
	"wftp/internal/pairing"
	"wftp/internal/peer"
	"wftp/internal/signaling"
)

type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

func fatalf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "wftpd: "+format+"\n", a...)
	os.Exit(2)
}

func main() {
	var stun listFlag
	cfgPath := flag.String("config", "", "config file (default ~/.config/wftp/host.toml)")
	initCfg := flag.Bool("init", false, "set up this machine: write a config (using -root, -id, -signal), print its pairing code and exit")
	pair := flag.Bool("pair", false, "print the pairing code for adding this host to another device, and exit")
	name := flag.String("name", "", "name shown in the app (default: this machine's name)")
	regToken := flag.String("registration-token", "", "token for registering with a restricted signaling server (with -init, saved to the config)")
	signalURL := flag.String("signal", "", "signaling server URL (overrides config)")
	id := flag.String("id", "", "host ID clients connect to (overrides config)")
	root := flag.String("root", "", "directory to share (overrides config)")
	readOnly := flag.Bool("read-only", false, "disallow writes (overrides config)")
	secretFlag := flag.String("secret", "", "shared secret (prefer config file or WFTP_SECRET)")
	verbose := flag.Bool("v", false, "debug logging")
	flag.Var(&stun, "stun", "extra STUN URL (repeatable)")
	flag.Parse()

	path, err := config.Path(*cfgPath, "host.toml")
	if err != nil {
		fatalf("%v", err)
	}
	if *initCfg {
		h := config.Host{Secret: config.NewSecret(), Signal: *signalURL, ID: *id, ReadOnly: *readOnly, Root: config.DefaultRoot(), RegistrationToken: *regToken}
		if *root != "" {
			if h.Root, err = filepath.Abs(*root); err != nil {
				fatalf("%v", err)
			}
		}
		if _, err := os.Stat(path); err == nil {
			fatalf("%s already exists. Use 'wftpd -pair' to show its pairing code", path)
		}
		if err := os.MkdirAll(h.Root, 0o755); err != nil {
			fatalf("create shared folder: %v", err)
		}
		if err := config.WriteHostTemplate(path, h); err != nil {
			fatalf("%v", err)
		}
		saved, err := config.LoadHost(path)
		if err != nil {
			fatalf("%v", err)
		}
		fmt.Printf("Wrote %s\nSharing: %s\n\n", path, saved.Root)
		printPairing(pairing.Info{Name: displayName(*name), Signal: saved.Signal, ID: saved.ID, Secret: saved.Secret})
		fmt.Println("\nThen start sharing with: wftpd")
		return
	}
	cfg, err := config.LoadHost(path)
	if err != nil {
		fatalf("%v", err)
	}

	set := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { set[f.Name] = true })
	pick := func(flagVal, cfgVal, def string) string {
		for _, v := range []string{flagVal, cfgVal, def} {
			if v != "" {
				return v
			}
		}
		return ""
	}
	hostname, _ := os.Hostname()
	signalFinal := pick(*signalURL, cfg.Signal, "ws://localhost:8070")
	idFinal := pick(*id, cfg.ID, hostname)
	rootFinal := pick(*root, cfg.Root, ".")
	secret := pick(*secretFlag, firstNonEmpty(os.Getenv("WFTP_SECRET"), cfg.Secret), "")
	ro := cfg.ReadOnly
	if set["read-only"] {
		ro = *readOnly
	}
	stuns := []string(stun)
	if len(stuns) == 0 {
		stuns = cfg.STUN
	}
	if secret == "" {
		fatalf("no shared secret. Run 'wftpd -init' to create %s, or set WFTP_SECRET", path)
	}
	if len(secret) < 16 {
		fmt.Fprintln(os.Stderr, "wftpd: warning: the secret is short and could be guessed; use a random one of 16 characters or more")
	}
	if *pair {
		info := pairing.Info{Name: displayName(*name), Signal: signalFinal, ID: idFinal, Secret: secret}
		info.STUN = stuns // only those chosen explicitly
		printPairing(info)
		return
	}

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	hostKey, err := config.LoadOrCreateKey(filepath.Join(filepath.Dir(path), "signal_key"), signaling.NewKey)
	if err != nil {
		fatalf("host key: %v", err)
	}
	registration := firstNonEmpty(*regToken, os.Getenv("WFTP_REGISTRATION_TOKEN"), cfg.RegistrationToken)
	log.Info("starting", "config", path, "signal", signalFinal, "id", idFinal, "root", rootFinal, "read_only", ro)
	err = agent.Run(ctx, agent.Config{
		Peer:     peer.Config{SignalURL: signalFinal, ICEServers: stuns, FallbackSTUN: peer.DefaultSTUN, HostKey: hostKey, RegistrationToken: registration, Logger: log},
		ID:       idFinal,
		Secret:   secret,
		Root:     rootFinal,
		ReadOnly: ro,
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Error("agent stopped", "err", err)
		os.Exit(1)
	}
}

func displayName(flagVal string) string {
	if flagVal != "" {
		return flagVal
	}
	host, _ := os.Hostname()
	return strings.TrimSuffix(host, ".local")
}

func printPairing(i pairing.Info) {
	fmt.Printf("Pairing code (in the app: Add host, then paste):\n\n  %s\n\nIt contains the secret, so share it only with devices you trust.\n", pairing.Encode(i))
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}
