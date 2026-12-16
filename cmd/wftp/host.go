package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"wftp/internal/agent"
	"wftp/internal/config"
	"wftp/internal/pairing"
	"wftp/internal/peer"
	"wftp/internal/signaling"
)

// hostFiles are the files belonging to one host config. They sit next to it,
// so hosts with different configs do not get in each other's way.
type hostFiles struct{ config, lock, state, log, key string }

func filesFor(explicit string) (hostFiles, error) {
	path, err := config.Path(explicit, "host.toml")
	if err != nil {
		return hostFiles{}, err
	}
	if path, err = filepath.Abs(path); err != nil {
		return hostFiles{}, err
	}
	base := strings.TrimSuffix(path, ".toml")
	return hostFiles{
		config: path,
		lock:   base + ".lock",
		state:  base + ".state.json",
		log:    base + ".log",
		key:    filepath.Join(filepath.Dir(path), "signal_key"),
	}, nil
}

// state is what a running host reports for "wftp status".
type state struct {
	PID      int       `json:"pid"`
	ID       string    `json:"id"`
	Root     string    `json:"root"`
	Signal   string    `json:"signal"`
	ReadOnly bool      `json:"read_only"`
	Started  time.Time `json:"started"`
	Online   bool      `json:"online"`
	Error    string    `json:"error,omitempty"`
}

func readState(path string) (state, error) {
	var s state
	data, err := os.ReadFile(path)
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(data, &s)
}

func writeState(path string, s state) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// running reports whether a host holds the lock. The lock is released by the
// system when the process ends, however it ends.
func running(f hostFiles) (bool, error) {
	release, err := acquireLock(f.lock)
	if errors.Is(err, errLocked) {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil // not even a config folder yet
	}
	if err != nil {
		return false, err
	}
	release()
	return false, nil
}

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
func prepare(fs *flag.FlagSet, o setupFlags, folder string) (hostFiles, bool, error) {
	f, err := filesFor(*o.cfg)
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
		if err := setValue(f.config, key, value); err != nil {
			return f, false, err
		}
	}
	return f, false, nil
}

// load reads a config and checks it has what sharing needs.
func load(f hostFiles) (config.Host, error) {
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
	h, err := load(f)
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
	f, err := filesFor(*cfg)
	if err != nil {
		return err
	}
	h, err := load(f)
	if err != nil {
		return err
	}
	printPairing(h, *name)
	return nil
}

func cmdStart(args []string) error {
	fs := newFlags("start")
	o := addSetupFlags(fs)
	foreground := fs.Bool("foreground", false, "stay in this terminal (for services such as systemd)")
	verbose := fs.Bool("v", false, "debug logging")
	plain, err := parse(fs, args, 1)
	if err != nil {
		return err
	}
	f, err := filesFor(*o.cfg)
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
	h, err := load(f)
	if err != nil {
		return err
	}
	if *foreground {
		return serve(f, h, *verbose)
	}
	if err := startBackground(f, *verbose); err != nil {
		return err
	}
	if created {
		fmt.Println()
		printPairing(h, "")
	}
	return nil
}

// serve shares the folder until interrupted.
func serve(f hostFiles, h config.Host, verbose bool) error {
	release, err := acquireLock(f.lock)
	if errors.Is(err, errLocked) {
		return errors.New("already running")
	}
	if err != nil {
		return err
	}
	defer release()

	level := slog.LevelInfo
	if verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	if len(h.Secret) < 16 {
		log.Warn("the secret is short and could be guessed; use a random one of 16 characters or more")
	}
	hostKey, err := config.LoadOrCreateKey(f.key, signaling.NewKey)
	if err != nil {
		return fmt.Errorf("host key: %w", err)
	}

	st := state{PID: os.Getpid(), ID: h.ID, Root: h.Root, Signal: h.Signal, ReadOnly: h.ReadOnly, Started: time.Now()}
	report := func(online bool, err error) {
		st.Online, st.Error = online, ""
		if err != nil {
			st.Error = err.Error()
		}
		if werr := writeState(f.state, st); werr != nil {
			log.Warn("write state", "err", werr)
		}
	}
	report(false, nil)
	defer os.Remove(f.state)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log.Info("starting", "config", f.config, "signal", h.Signal, "id", h.ID, "root", h.Root, "read_only", h.ReadOnly)
	err = agent.Run(ctx, agent.Config{
		Peer: peer.Config{SignalURL: h.Signal, ICEServers: h.STUN, FallbackSTUN: peer.DefaultSTUN, HostKey: hostKey,
			RegistrationToken: pick(os.Getenv("WFTP_REGISTRATION_TOKEN"), h.RegistrationToken), OnStatus: report, Logger: log},
		ID:       h.ID,
		Secret:   h.Secret,
		Root:     h.Root,
		ReadOnly: h.ReadOnly,
	})
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// startBackground runs "start --foreground" as a separate process and waits
// until it has registered with the signaling server.
func startBackground(f hostFiles, verbose bool) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	logFile, err := os.OpenFile(f.log, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer logFile.Close()
	args := []string{"start", "--foreground", "--config", f.config}
	if verbose {
		args = append(args, "-v")
	}
	cmd := exec.Command(exe, args...)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()

	var last state
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		select {
		case <-exited:
			data, _ := os.ReadFile(f.log)
			return fmt.Errorf("could not start:\n%s", strings.TrimSpace(string(data)))
		case <-time.After(100 * time.Millisecond):
		}
		if st, err := readState(f.state); err == nil && st.PID == cmd.Process.Pid {
			last = st
			if st.Online {
				fmt.Printf("Sharing %s\nRunning in the background. Use 'wftp status' and 'wftp stop'.\n", st.Root)
				return nil
			}
		}
	}
	fmt.Println("Started, but not connected to the signaling server yet. It keeps trying.")
	if last.Error != "" {
		fmt.Println("Last error:", last.Error)
	}
	return nil
}

func cmdStatus(args []string) error {
	fs := newFlags("status")
	cfg := fs.String("config", "", "config file")
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	f, err := filesFor(*cfg)
	if err != nil {
		return err
	}
	up, err := running(f)
	if err != nil {
		return err
	}
	if !up {
		fmt.Println("Not running. Start it with: wftp start")
		return nil
	}
	st, err := readState(f.state)
	if err != nil {
		return fmt.Errorf("running, but its state cannot be read: %w", err)
	}
	connection := "connected to the signaling server"
	if !st.Online {
		connection = "NOT connected, retrying"
		if st.Error != "" {
			connection += " (" + st.Error + ")"
		}
	}
	access := "read and write"
	if st.ReadOnly {
		access = "read only"
	}
	fmt.Printf("Running (pid %d, for %s)\n  Status:  %s\n  Folder:  %s (%s)\n  Host ID: %s\n  Server:  %s\n",
		st.PID, time.Since(st.Started).Round(time.Second), connection, st.Root, access, st.ID, st.Signal)
	return nil
}

// stopHost stops the background host and reports whether one was running.
func stopHost(f hostFiles) (bool, error) {
	up, err := running(f)
	if err != nil || !up {
		return false, err
	}
	st, err := readState(f.state)
	if err != nil {
		return true, fmt.Errorf("cannot tell which process to stop: %w", err)
	}
	p, err := os.FindProcess(st.PID)
	if err != nil {
		return true, err
	}
	if err := terminate(p); err != nil {
		return true, fmt.Errorf("stop process %d: %w", st.PID, err)
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		if up, err := running(f); err != nil || !up {
			_ = os.Remove(f.state)
			return true, err
		}
		time.Sleep(100 * time.Millisecond)
	}
	return true, fmt.Errorf("process %d did not stop", st.PID)
}

func cmdStop(args []string) error {
	fs := newFlags("stop")
	cfg := fs.String("config", "", "config file")
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	f, err := filesFor(*cfg)
	if err != nil {
		return err
	}
	was, err := stopHost(f)
	if err != nil {
		return err
	}
	if was {
		fmt.Println("Stopped.")
	} else {
		fmt.Println("Not running.")
	}
	return nil
}

func cmdRestart(args []string) error {
	fs := newFlags("restart")
	cfg := fs.String("config", "", "config file")
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	f, err := filesFor(*cfg)
	if err != nil {
		return err
	}
	// Check the config first, so a mistake does not leave sharing stopped.
	if _, err := load(f); err != nil {
		return err
	}
	if _, err := stopHost(f); err != nil {
		return err
	}
	return startBackground(f, false)
}

func cmdLogs(args []string) error {
	fs := newFlags("logs")
	cfg := fs.String("config", "", "config file")
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	f, err := filesFor(*cfg)
	if err != nil {
		return err
	}
	file, err := os.Open(f.log)
	if errors.Is(err, os.ErrNotExist) {
		fmt.Println("No log yet.")
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	// The last 16 KB are enough to see what is going on.
	if info, err := file.Stat(); err == nil && info.Size() > 16<<10 {
		if _, err := file.Seek(-16<<10, io.SeekEnd); err != nil {
			return err
		}
	}
	_, err = io.Copy(os.Stdout, file)
	return err
}
