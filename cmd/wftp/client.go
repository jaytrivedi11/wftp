package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strings"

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
	if c.Host == "" || c.Secret == "" || c.Secret == config.Placeholder {
		return c, errors.New("the client is not set up yet. Run 'wftp client setup'")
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

// pairClient saves what a pairing code contains.
func pairClient(path, code string) error {
	// Terminals often wrap the code, so ignore any whitespace in it.
	info, err := pairing.Decode(strings.Join(strings.Fields(code), ""))
	if err != nil {
		return err
	}
	if err := createClient(path); err != nil {
		return err
	}
	for _, kv := range [][2]string{{"signal", info.Signal}, {"host", info.ID}, {"secret", info.Secret}, {"stun", strings.Join(info.STUN, ",")}} {
		if err := setValue("client", path, kv[0], kv[1]); err != nil {
			return err
		}
	}
	return nil
}

// readCode asks for the code, which keeps the secret out of the shell history.
func readCode() (string, error) {
	fmt.Print("Paste the pairing code from the host and press Enter:\n> ")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if strings.TrimSpace(line) == "" {
		return "", errors.Join(errors.New("no pairing code given"), err)
	}
	return line, nil
}

func clientSetup(args []string) error {
	fs := newFlags("client setup")
	cfg := fs.String("config", "", "config file")
	plain, err := parse(fs, args, 1)
	if err != nil {
		return err
	}
	s, err := serviceFor("client", *cfg)
	if err != nil {
		return err
	}
	code := pick(plain...)
	if code == "" {
		if code, err = readCode(); err != nil {
			return err
		}
	}
	if err := pairClient(s.config, code); err != nil {
		return err
	}
	fmt.Println("Saved. Start it with: wftp client start")
	return hintRestart(s)
}

func clientStart(args []string) error {
	fs := newFlags("client start")
	cfg := fs.String("config", "", "config file")
	port := fs.String("port", "", "local SFTP port (saved)")
	relayOnly := fs.Bool("relay-only", false, "connect only through the TURN relay (to test it)")
	inForeground := fs.Bool("foreground", false, "stay in this terminal")
	verbose := fs.Bool("v", false, "debug logging")
	plain, err := parse(fs, args, 1)
	if err != nil {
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
	if code := pick(plain...); code != "" {
		if err := pairClient(s.config, code); err != nil {
			return err
		}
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
		return runGateway(ctx, c, *relayOnly, log, func() { report(true, nil) })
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
