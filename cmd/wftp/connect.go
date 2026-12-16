package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"wftp/internal/auth"
	"wftp/internal/config"
	"wftp/internal/gateway"
	"wftp/internal/peer"
	"wftp/internal/signaling"
)

// cmdConnect runs the local SFTP gateway to a remote host.
func cmdConnect(args []string) error {
	var stun listFlag
	fs := newFlags("connect")
	cfgPath := fs.String("config", "", "config file (default ~/.config/wftp/client.toml)")
	initCfg := fs.Bool("init", false, "write a new config file and exit (use -secret and -host to fill it in)")
	signalURL := fs.String("signal", "", "signaling server URL (overrides config)")
	host := fs.String("host", "", "ID of the host to connect to (overrides config)")
	listen := fs.String("listen", "", "local SFTP listen address (overrides config)")
	secretFlag := fs.String("secret", "", "shared secret (prefer config file or WFTP_SECRET)")
	verbose := fs.Bool("v", false, "debug logging")
	relayOnly := fs.Bool("relay-only", false, "connect only through the TURN relay (to test it)")
	fs.Var(&stun, "stun", "extra STUN URL (repeatable)")
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}

	path, err := config.Path(*cfgPath, "client.toml")
	if err != nil {
		return err
	}
	if *initCfg {
		if err := config.WriteClientTemplate(path, pick(*secretFlag, os.Getenv("WFTP_SECRET")), *host); err != nil {
			return err
		}
		fmt.Printf("Wrote %s\nSet 'secret' (same as the host's) and 'host' in it, then run: wftp connect\n", path)
		return nil
	}
	cfg, err := config.LoadClient(path)
	if err != nil {
		return err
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
		return fmt.Errorf("host and secret are required. Run 'wftp connect --init' to create %s and edit it", path)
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
		return fmt.Errorf("start gateway: %w", err)
	}
	log.Info("SFTP gateway ready (any username, password = shared secret)",
		"addr", gw.Addr().String(), "host", hostFinal, "signal", signalFinal)
	if err := gw.Serve(ctx); err != nil {
		return fmt.Errorf("gateway stopped: %w", err)
	}
	return nil
}
