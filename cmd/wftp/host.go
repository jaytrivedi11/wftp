package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"wftp/internal/agent"
	"wftp/internal/config"
	"wftp/internal/pairing"
	"wftp/internal/peer"
	"wftp/internal/signaling"
)

// setupFlags are the options that can go into a new config.
type setupFlags struct {
	cfg, signal, id, token *string
	readOnly               *bool
}

func addSetupFlags(fs *flag.FlagSet) setupFlags {
	return setupFlags{
		cfg:      fs.String("config", "", "config file (default ~/.config/wftp/host.toml)"),
		signal:   fs.String("signal", "", "signaling server URL"),
		id:       fs.String("id", "", "host ID clients connect to"),
		token:    fs.String("registration-token", "", "token for a restricted signaling server"),
		readOnly: fs.Bool("read-only", false, "disallow uploads, edits and deletes"),
	}
}

// prepare creates the config on first use, and otherwise saves the folder and
// options given on the command line. It reports whether the config is new.
func prepare(fs *flag.FlagSet, o setupFlags, folder string) (service, bool, error) {
	f, err := serviceFor("host", *o.cfg)
	if err != nil {
		return f, false, err
	}
	if folder != "" {
		if folder, err = filepath.Abs(folder); err != nil {
			return f, false, err
		}
	}
	_, err = os.Stat(f.config)
	if errors.Is(err, os.ErrNotExist) {
		h := config.Host{Secret: config.NewSecret(), Signal: *o.signal, ID: *o.id, ReadOnly: *o.readOnly, Root: folder, RegistrationToken: *o.token}
		if h.Root == "" {
			h.Root = config.DefaultRoot()
		}
		if err := os.MkdirAll(h.Root, 0o755); err != nil {
			return f, false, fmt.Errorf("create shared folder: %w", err)
		}
		return f, true, config.WriteHostTemplate(f.config, h)
	}
	if err != nil {
		return f, false, err
	}

	changes := map[string]string{}
	if folder != "" {
		if info, err := os.Stat(folder); err != nil || !info.IsDir() {
			return f, false, fmt.Errorf("%s is not a folder", folder)
		}
		changes["root"] = folder
	}
	fs.Visit(func(fl *flag.Flag) {
		switch fl.Name {
		case "signal", "id":
			changes[fl.Name] = fl.Value.String()
		case "registration-token":
			changes["registration_token"] = fl.Value.String()
		case "read-only":
			changes["read_only"] = fl.Value.String()
		}
	})
	for key, value := range changes {
		if err := setValue("host", f.config, key, value); err != nil {
			return f, false, err
		}
	}
	return f, false, nil
}

// load reads a config and checks it has what sharing needs.
func loadHost(f service) (config.Host, error) {
	if _, err := os.Stat(f.config); errors.Is(err, os.ErrNotExist) {
		return config.Host{}, fmt.Errorf("not set up yet (no %s). Run 'wftp start'", f.config)
	}
	h, err := config.LoadHost(f.config)
	if err != nil {
		return h, err
	}
	h.Secret = pick(os.Getenv("WFTP_SECRET"), h.Secret)
	h.Signal = pick(h.Signal, config.DefaultSignal)
	switch {
	case h.Secret == "":
		return h, fmt.Errorf("no secret in %s", f.config)
	case h.ID == "":
		return h, fmt.Errorf("no id in %s", f.config)
	case h.Root == "":
		return h, fmt.Errorf("no root (folder to share) in %s", f.config)
	}
	return h, nil
}

func printPairing(h config.Host, name string) {
	if name == "" {
		host, _ := os.Hostname()
		name = strings.TrimSuffix(host, ".local")
	}
	code := pairing.Encode(pairing.Info{Name: name, Signal: h.Signal, ID: h.ID, Secret: h.Secret, STUN: h.STUN})
	fmt.Printf("Pairing code (in the app: Add host, then paste):\n\n  %s\n\nIt contains the secret, so share it only with devices you trust.\n", code)
}

func cmdInit(args []string) error {
	fs := newFlags("init")
	o := addSetupFlags(fs)
	name := fs.String("name", "", "name shown in the app")
	plain, err := parse(fs, args, 1)
	if err != nil {
		return err
	}
	f, created, err := prepare(fs, o, pick(plain...))
	if err != nil {
		return err
	}
	h, err := loadHost(f)
	if err != nil {
		return err
	}
	if created {
		fmt.Println("Wrote", f.config)
	}
	fmt.Printf("Folder to share: %s\n\n", h.Root)
	printPairing(h, *name)
	return nil
}

func cmdPair(args []string) error {
	fs := newFlags("pair")
	cfg := fs.String("config", "", "config file")
	name := fs.String("name", "", "name shown in the app")
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	f, err := serviceFor("host", *cfg)
	if err != nil {
		return err
	}
	h, err := loadHost(f)
	if err != nil {
		return err
	}
	printPairing(h, *name)
	return nil
}

func cmdStart(args []string) error {
	fs := newFlags("start")
	o := addSetupFlags(fs)
	inForeground := fs.Bool("foreground", false, "stay in this terminal (for services such as systemd)")
	verbose := fs.Bool("v", false, "debug logging")
	plain, err := parse(fs, args, 1)
	if err != nil {
		return err
	}
	f, err := serviceFor("host", *o.cfg)
	if err != nil {
		return err
	}
	if up, err := running(f); err != nil {
		return err
	} else if up {
		return errors.New("already running. See 'wftp status', or 'wftp restart' to apply changes")
	}
	f, created, err := prepare(fs, o, pick(plain...))
	if err != nil {
		return err
	}
	h, err := loadHost(f)
	if err != nil {
		return err
	}
	if *inForeground {
		return serveHost(f, h, *verbose)
	}
	if err := background(f, *verbose); err != nil {
		return err
	}
	if created {
		fmt.Println()
		printPairing(h, "")
	}
	return nil
}

// serveHost shares the folder until interrupted.
func serveHost(f service, h config.Host, verbose bool) error {
	details := [][2]string{{"Folder", h.Root}, {"Writes", strconv.FormatBool(!h.ReadOnly)}, {"Host ID", h.ID}, {"Server", h.Signal}}
	return foreground(f, details, verbose, func(ctx context.Context, log *slog.Logger, report func(bool, error)) error {
		if len(h.Secret) < 16 {
			log.Warn("the secret is short and could be guessed; use a random one of 16 characters or more")
		}
		hostKey, err := config.LoadOrCreateKey(filepath.Join(filepath.Dir(f.config), "signal_key"), signaling.NewKey)
		if err != nil {
			return fmt.Errorf("host key: %w", err)
		}
		log.Info("starting", "config", f.config, "signal", h.Signal, "id", h.ID, "root", h.Root, "read_only", h.ReadOnly)
		return agent.Run(ctx, agent.Config{
			Peer: peer.Config{SignalURL: h.Signal, ICEServers: h.STUN, FallbackSTUN: peer.DefaultSTUN, HostKey: hostKey,
				RegistrationToken: pick(os.Getenv("WFTP_REGISTRATION_TOKEN"), h.RegistrationToken), OnStatus: report, Logger: log},
			ID:       h.ID,
			Secret:   h.Secret,
			Root:     h.Root,
			ReadOnly: h.ReadOnly,
		})
	})
}
