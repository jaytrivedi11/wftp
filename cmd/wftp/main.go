// Command wftp is the client side: it connects to a remote host over WebRTC
// and exposes it as a local SFTP server for the desktop app, Cyberduck, etc.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"wftp/internal/auth"
	"wftp/internal/config"
	"wftp/internal/gateway"
	"wftp/internal/peer"
	"wftp/internal/signaling"
)

type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

func fatalf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "wftp: "+format+"\n", a...)
	os.Exit(2)
}

func pick(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func main() {
	var stun listFlag
	cfgPath := flag.String("config", "", "config file (default ~/.config/wftp/client.toml)")
	initCfg := flag.Bool("init", false, "write a new config file and exit (use -secret and -host to fill it in)")
	signalURL := flag.String("signal", "", "signaling server URL (overrides config)")
	host := flag.String("host", "", "ID of the host to connect to (overrides config)")
	listen := flag.String("listen", "", "local SFTP listen address (overrides config)")
	secretFlag := flag.String("secret", "", "shared secret (prefer config file or WFTP_SECRET)")
	verbose := flag.Bool("v", false, "debug logging")
	relayOnly := flag.Bool("relay-only", false, "connect only through the TURN relay (to test it)")
	flag.Var(&stun, "stun", "extra STUN URL (repeatable)")
	flag.Parse()

	path, err := config.Path(*cfgPath, "client.toml")
	if err != nil {
		fatalf("%v", err)
	}
	if *initCfg {
		if err := config.WriteClientTemplate(path, pick(*secretFlag, os.Getenv("WFTP_SECRET")), *host); err != nil {
			fatalf("%v", err)
		}
		fmt.Printf("Wrote %s\nSet 'secret' (same as the host's) and 'host' in it, then run: wftp\n", path)
		return
	}
	cfg, err := config.LoadClient(path)
	if err != nil {
		fatalf("%v", err)
	}

	signalFinal := pick(*signalURL, cfg.Signal, "ws://localhost:8070")
	hostFinal := pick(*host, cfg.Host)
	listenFinal := pick(*listen, cfg.Listen, "127.0.0.1:2222")
	secret := pick(*secretFlag, os.Getenv("WFTP_SECRET"), cfg.Secret)
	stuns := []string(stun)
	if len(stuns) == 0 {
		stuns = cfg.STUN
	}
	if hostFinal == "" || secret == "" || secret == config.Placeholder {
		fatalf("host and secret are required. Run 'wftp -init' to create %s and edit it", path)
	}

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	peerCfg := peer.Config{SignalURL: signalFinal, ICEServers: stuns, FallbackSTUN: peer.DefaultSTUN, RelayOnly: *relayOnly, AccessToken: signaling.AccessToken(secret), Logger: log}
	client := peer.NewClient(peerCfg, hostFinal,
		func(s peer.Stream) error { return auth.Client(s, []byte(secret), s.ChannelBinding()) })
	defer client.Close()

	open := func(ctx context.Context) (io.ReadWriteCloser, error) {
		s, err := client.OpenStream(ctx)
		if err != nil {
			return nil, err
		}
		return s, nil
	}

	dir, _ := config.Dir()
	gw, err := gateway.Listen(gateway.Config{
		Listen:      listenFinal,
		Password:    secret,
		HostKeyPath: filepath.Join(dir, "gateway_host_key"),
		Open:        open,
		Logger:      log,
	})
	if err != nil {
		log.Error("start gateway", "err", err)
		os.Exit(1)
	}
	log.Info("SFTP gateway ready (any username, password = shared secret)",
		"addr", gw.Addr().String(), "host", hostFinal, "signal", signalFinal)
	if err := gw.Serve(ctx); err != nil {
		log.Error("gateway stopped", "err", err)
		os.Exit(1)
	}
}
