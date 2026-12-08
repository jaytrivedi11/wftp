// Command wftp-signal runs the WebRTC signaling server.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"wftp/internal/signaling"
)

func main() {
	addr := flag.String("addr", ":8070", "listen address")
	registry := flag.String("registry", "hosts.json", "file recording who owns each host ID")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	sig := signaling.NewServer(log)
	if err := sig.UseRegistry(*registry); err != nil {
		log.Error("open registry", "err", err)
		os.Exit(1)
	}
	sig.RegistrationToken = os.Getenv("REGISTRATION_TOKEN")
	if sig.RegistrationToken == "" {
		log.Warn("anyone can register a host; set REGISTRATION_TOKEN to restrict this")
	}
	// From the environment (see deploy/signal.env.example), so the secret is
	// not visible in the process list or the repository.
	sig.TURN = signaling.TURN{Address: os.Getenv("TURN_SERVER"), Secret: os.Getenv("TURN_SECRET")}
	switch {
	case sig.TURN.Address != "" && sig.TURN.Secret != "":
		log.Info("TURN enabled", "server", sig.TURN.Address)
	case sig.TURN.Address != "" || sig.TURN.Secret != "":
		log.Warn("TURN disabled: set both TURN_SERVER and TURN_SECRET")
	}
	srv := &http.Server{
		Addr:              *addr,
		Handler:           sig.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Info("signaling server listening", "addr", *addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("server failed", "err", err)
		os.Exit(1)
	}
}
