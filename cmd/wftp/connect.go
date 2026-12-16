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

func newPeerClient(c config.Client, password string, relayOnly bool, log *slog.Logger) *peer.Client {
	peerCfg := peer.Config{SignalURL: c.Signal, ICEServers: c.STUN, FallbackSTUN: peer.DefaultSTUN, RelayOnly: relayOnly, AccessToken: signaling.AccessToken(c.Secret), Logger: log}
	return peer.NewClient(peerCfg, c.Host,
		func(s peer.Stream) error {
			return auth.Client(s, c.Device, auth.Key(c.Secret, password), s.ChannelBinding())
		})
}

// runGateway serves local SFTP and forwards it to the host, until ctx ends.
func runGateway(ctx context.Context, c config.Client, password string, relayOnly bool, log *slog.Logger, ready func()) error {
	client := newPeerClient(c, password, relayOnly, log)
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
		Listen:      c.Listen,
		Password:    c.Secret,
		HostKeyPath: filepath.Join(dir, "gateway_host_key"),
		Open:        open,
		OpenPort: func(ctx context.Context, port int) (io.ReadWriteCloser, error) {
			s, err := client.OpenPort(ctx, port)
			if err != nil {
				return nil, err
			}
			return s, nil
		},
		Logger: log,
	})
	if err != nil {
		return fmt.Errorf("start gateway: %w", err)
	}
	// The desktop app reads the address from this line.
	log.Info("SFTP gateway ready (any username, password = device secret)",
		"addr", gw.Addr().String(), "host", c.Host, "signal", c.Signal)
	if ready != nil {
		ready()
	}
	if err := gw.Serve(ctx); err != nil {
		return fmt.Errorf("gateway stopped: %w", err)
	}
	return nil
}

// cmdConnect runs the gateway with everything given as options. The desktop
// app uses it; people use "wftp client".
func cmdConnect(args []string) error {
	var stun listFlag
	fs := newFlags("connect")
	cfgPath := fs.String("config", "", "config file (default ~/.config/wftp/client.toml)")
	signalURL := fs.String("signal", "", "signaling server URL (overrides config)")
	host := fs.String("host", "", "ID of the host to connect to (overrides config)")
	listen := fs.String("listen", "", "local SFTP listen address (overrides config)")
	secretFlag := fs.String("secret", "", "shared secret (prefer config file or WFTP_SECRET)")
	verbose := fs.Bool("v", false, "debug logging")
	device := fs.String("device", "", "this device's ID on the host (or WFTP_DEVICE)")
	relayOnly := fs.Bool("relay-only", false, "connect only through the TURN relay (to test it)")
	fs.Var(&stun, "stun", "extra STUN URL (repeatable)")
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}

	path, err := config.Path(*cfgPath, "client.toml")
	if err != nil {
		return err
	}
	c, err := config.LoadClient(path)
	if err != nil {
		return err
	}
	c.Signal = pick(*signalURL, c.Signal, config.DefaultSignal)
	c.Host = pick(*host, c.Host)
	c.Listen = pick(*listen, c.Listen, defaultListen)
	c.Secret = pick(*secretFlag, os.Getenv("WFTP_SECRET"), c.Secret)
	c.Device = pick(*device, os.Getenv("WFTP_DEVICE"), c.Device)
	if len(stun) > 0 {
		c.STUN = stun
	}
	if c.Host == "" || c.Device == "" || c.Secret == "" || c.Secret == config.Placeholder {
		return fmt.Errorf("this device has not been added to a host. Run 'wftp client add'")
	}

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runGateway(ctx, c, os.Getenv("WFTP_PASSWORD"), *relayOnly, log, nil)
}
