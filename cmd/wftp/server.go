package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"wftp/internal/config"
	"wftp/internal/signaling"
)

func loadServer(s service) (config.Server, error) {
	c, err := config.LoadServer(s.config)
	if err != nil {
		return c, err
	}
	// The environment wins, as it does for wftp-signal.
	c.RegistrationToken = pick(os.Getenv("REGISTRATION_TOKEN"), c.RegistrationToken)
	c.TURNServer = pick(os.Getenv("TURN_SERVER"), c.TURNServer)
	c.TURNSecret = pick(os.Getenv("TURN_SECRET"), c.TURNSecret)
	if c.Port == 0 {
		c.Port = config.DefaultPort
	}
	return c, nil
}

// createServer writes a settings file if there is none.
func createServer(path string) error {
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return config.WriteServerTemplate(path)
}

func serverStart(args []string) error {
	fs := newFlags("server start")
	cfg := fs.String("config", "", "config file")
	port := fs.String("port", "", "port to listen on (saved)")
	inForeground := fs.Bool("foreground", false, "stay in this terminal (for services such as systemd)")
	verbose := fs.Bool("v", false, "debug logging")
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	s, err := serviceFor("server", *cfg)
	if err != nil {
		return err
	}
	if up, err := running(s); err != nil {
		return err
	} else if up {
		return errors.New("already running. See 'wftp server status', or 'wftp server restart'")
	}
	if err := createServer(s.config); err != nil {
		return err
	}
	if *port != "" {
		if err := setValue("server", s.config, "port", *port); err != nil {
			return err
		}
	}
	c, err := loadServer(s)
	if err != nil {
		return err
	}
	if !*inForeground {
		if err := background(s, *verbose); err != nil {
			return err
		}
		if c.RegistrationToken == "" {
			fmt.Println("\nWarning: anyone who reaches this server can register a host.\nTo restrict it: wftp server config set registration_token <a long random value>")
		}
		return nil
	}
	addr := net.JoinHostPort(c.Address, strconv.Itoa(c.Port))
	// Hosts and clients need a name or IP address that reaches this machine.
	url := fmt.Sprintf("ws://%s:%d", pick(strings.TrimSpace(c.Address), "<this-machine's-address>"), c.Port)
	details := [][2]string{{"Listens", addr}, {"URL", url}}
	return foreground(s, details, *verbose, func(ctx context.Context, log *slog.Logger, report func(bool, error)) error {
		return signaling.Run(ctx, signaling.Options{
			Addr:              addr,
			Registry:          filepath.Join(filepath.Dir(s.config), "server-hosts.json"),
			RegistrationToken: c.RegistrationToken,
			TURN:              signaling.TURN{Address: c.TURNServer, Secret: c.TURNSecret},
			Logger:            log,
			OnReady:           func() { report(true, nil) },
		})
	})
}
