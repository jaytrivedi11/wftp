// Package agent wires the host side together: WebRTC peer + authentication +
// SFTP file server.
package agent

import (
	"context"
	"io"
	"log/slog"

	"wftp/internal/auth"
	"wftp/internal/fsserver"
	"wftp/internal/peer"
	"wftp/internal/signaling"
)

// Config configures the host agent.
type Config struct {
	Peer     peer.Config
	ID       string
	Secret   string
	Root     string
	ReadOnly bool
}

// Run shares cfg.Root until ctx is cancelled.
func Run(ctx context.Context, cfg Config) error {
	log := cfg.Peer.Logger
	if log == nil {
		log = slog.Default()
	}
	fsrv, err := fsserver.New(cfg.Root, cfg.ReadOnly)
	if err != nil {
		return err
	}
	defer fsrv.Close()

	secret := []byte(cfg.Secret)
	authenticate := func(s peer.Stream) error {
		return auth.Server(s, secret, s.ChannelBinding())
	}
	handler := func(_ context.Context, rwc io.ReadWriteCloser) {
		defer rwc.Close()
		log.Info("sftp session started")
		if err := fsrv.Serve(rwc); err != nil {
			log.Warn("sftp session ended with error", "err", err)
			return
		}
		log.Info("sftp session ended")
	}
	cfg.Peer.AccessToken = signaling.AccessToken(cfg.Secret)
	return peer.NewHost(cfg.Peer, cfg.ID, authenticate, handler).Run(ctx)
}
