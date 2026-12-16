// Command wftp-signal runs the WebRTC signaling server on its own, for
// services such as systemd. "wftp server" does the same with a settings file.
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"wftp/internal/signaling"
)

func main() {
	addr := flag.String("addr", ":8070", "listen address")
	registry := flag.String("registry", "hosts.json", "file recording who owns each host ID")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Secrets come from the environment (see deploy/signal.env.example), so
	// they are not visible in the process list or the repository.
	err := signaling.Run(ctx, signaling.Options{
		Addr:              *addr,
		Registry:          *registry,
		RegistrationToken: os.Getenv("REGISTRATION_TOKEN"),
		TURN:              signaling.TURN{Address: os.Getenv("TURN_SERVER"), Secret: os.Getenv("TURN_SECRET")},
		Logger:            log,
	})
	if err != nil {
		log.Error("server failed", "err", err)
		os.Exit(1)
	}
}
