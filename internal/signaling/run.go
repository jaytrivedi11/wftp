package signaling

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// Options configures a standalone signaling server.
type Options struct {
	Addr string
	// Registry is the file recording who owns each host ID.
	Registry          string
	RegistrationToken string
	TURN              TURN
	Logger            *slog.Logger
	// OnReady, when set, is called once the server accepts connections.
	OnReady func()
}

// Run serves signaling until ctx is cancelled.
func Run(ctx context.Context, o Options) error {
	log := o.Logger
	if log == nil {
		log = slog.Default()
	}
	sig := NewServer(log)
	if err := sig.UseRegistry(o.Registry); err != nil {
		return err
	}
	sig.RegistrationToken = o.RegistrationToken
	if o.RegistrationToken == "" {
		log.Warn("anyone can register a host; set a registration token to restrict this")
	}
	sig.TURN = o.TURN
	switch {
	case o.TURN.Address != "" && o.TURN.Secret != "":
		log.Info("TURN enabled", "server", o.TURN.Address)
	case o.TURN.Address != "" || o.TURN.Secret != "":
		log.Warn("TURN disabled: set both the TURN server and the TURN secret")
	}
	ln, err := net.Listen("tcp", o.Addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: sig.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Info("signaling server listening", "addr", ln.Addr().String())
	if o.OnReady != nil {
		o.OnReady()
	}
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
