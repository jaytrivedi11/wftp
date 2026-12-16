package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"wftp/internal/config"
	"wftp/internal/pairing"
)

const defaultListen = "127.0.0.1:2222"

func loadClient(s service) (config.Client, error) {
	c, err := config.LoadClient(s.config)
	if err != nil {
		return c, err
	}
	c.Signal = pick(c.Signal, config.DefaultSignal)
	c.Listen = pick(c.Listen, defaultListen)
	c.Secret = pick(os.Getenv("WFTP_SECRET"), c.Secret)
	if c.Host == "" || c.Device == "" || c.Secret == "" || c.Secret == config.Placeholder {
		return c, errors.New("this device has not been added to a host yet. Run 'wftp client add'")
	}
	return c, nil
}

// createClient writes a settings file if there is none.
func createClient(path string) error {
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return config.WriteClientTemplate(path, "", "")
}

// saveGrant saves what the host gave this device.
func saveGrant(path string, g pairing.Grant) error {
	if err := createClient(path); err != nil {
		return err
	}
	for _, kv := range [][2]string{{"signal", g.Signal}, {"host", g.ID}, {"device", g.Device}, {"secret", g.Secret},
		{"password_required", strconv.FormatBool(g.PasswordRequired)}, {"stun", strings.Join(g.STUN, ",")}} {
		if err := setValue("client", path, kv[0], kv[1]); err != nil {
			return err
		}
	}
	return nil
}

// waitForHost shows a new code every minute until a host accepts one.
func waitForHost(ctx context.Context, signalURL string, show func(code string), mistake func(error)) (pairing.Grant, error) {
	name, _ := os.Hostname()
	name = strings.TrimSuffix(name, ".local")
	for {
		code := pairing.NewCode()
		show(code)
		wait, cancel := context.WithTimeout(ctx, pairing.Lifetime)
		g, err := pairing.Wait(wait, signalURL, code, name)
		cancel()
		switch {
		case err == nil:
			return g, nil
		case ctx.Err() != nil:
			return g, ctx.Err()
		case errors.Is(err, context.DeadlineExceeded), errors.Is(err, pairing.ErrCodeUsed):
		case errors.Is(err, pairing.ErrWrongCode):
			mistake(err)
		default:
			return g, err
		}
	}
}

func clientAdd(args []string) error {
	fs := newFlags("client add")
	cfg := fs.String("config", "", "config file")
	signalURL := fs.String("signal", "", "signaling server URL (must be the host's)")
	asJSON := fs.Bool("json", false, "for the desktop app: report as JSON and do not save")
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	s, err := serviceFor("client", *cfg)
	if err != nil {
		return err
	}
	saved, err := config.LoadClient(s.config)
	if err != nil && !*asJSON {
		return err
	}
	server := pick(*signalURL, saved.Signal, config.DefaultSignal)
	out := json.NewEncoder(os.Stdout)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	g, err := waitForHost(ctx, server, func(code string) {
		if *asJSON {
			_ = out.Encode(map[string]any{"code": code, "seconds": int(pairing.Lifetime.Seconds())})
			return
		}
		fmt.Printf("\nOn the host, run:   wftp add %s\n(a new code appears in %d seconds; Ctrl+C to stop)\n", code, int(pairing.Lifetime.Seconds()))
	}, func(err error) {
		if !*asJSON {
			fmt.Println(err)
		}
	})
	if errors.Is(err, context.Canceled) {
		return nil
	}
	if err != nil {
		return err
	}
	if *asJSON {
		return out.Encode(map[string]any{"host": g})
	}
	if err := saveGrant(s.config, g); err != nil {
		return err
	}
	fmt.Printf("\nAdded to %s.\n", g.Name)
	if g.PasswordRequired {
		fmt.Println("It asks for a password, which the owner of the host has.")
	}
	fmt.Println("Start it with: wftp client start")
	return hintRestart(s)
}

func clientStart(args []string) error {
	fs := newFlags("client start")
	cfg := fs.String("config", "", "config file")
	port := fs.String("port", "", "local SFTP port (saved)")
	relayOnly := fs.Bool("relay-only", false, "connect only through the TURN relay (to test it)")
	inForeground := fs.Bool("foreground", false, "stay in this terminal")
	verbose := fs.Bool("v", false, "debug logging")
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	s, err := serviceFor("client", *cfg)
	if err != nil {
		return err
	}
	if up, err := running(s); err != nil {
		return err
	} else if up {
		return errors.New("already running. See 'wftp client status', or 'wftp client restart'")
	}
	if *port != "" {
		if err := createClient(s.config); err != nil {
			return err
		}
		if err := setValue("client", s.config, "port", *port); err != nil {
			return err
		}
	}
	c, err := loadClient(s)
	if err != nil {
		return err
	}
	// The background process gets the password from the one that asked.
	password := os.Getenv("WFTP_PASSWORD")
	if c.PasswordRequired && password == "" {
		if password, err = readPassword("Password: "); err != nil || password == "" {
			return errors.Join(errors.New("this host needs a password"), err)
		}
		if err := os.Setenv("WFTP_PASSWORD", password); err != nil {
			return err
		}
	}
	// --relay-only is a one-off test, so it does not run in the background.
	if !*inForeground && !*relayOnly {
		return background(s, *verbose)
	}
	h, p, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return fmt.Errorf("listen address %q: %w", c.Listen, err)
	}
	details := [][2]string{{"SFTP", h + " port " + p}, {"Login", "any user name; password from 'wftp client password'"}, {"Host ID", c.Host}, {"Server", c.Signal}}
	return foreground(s, details, *verbose, func(ctx context.Context, log *slog.Logger, report func(bool, error)) error {
		return runGateway(ctx, c, password, *relayOnly, log, func() { report(true, nil) })
	})
}

func clientPassword(args []string) error {
	fs := newFlags("client password")
	cfg := fs.String("config", "", "config file")
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	s, err := serviceFor("client", *cfg)
	if err != nil {
		return err
	}
	c, err := loadClient(s)
	if err != nil {
		return err
	}
	fmt.Println(c.Secret)
	return nil
}
