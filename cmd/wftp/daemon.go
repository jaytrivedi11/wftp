package main

// Running in the background is the same for the host, the client and the
// server: each has a settings file with a lock, a state file and a log beside it.

import (
	"context"
	"encoding/json"
	"errors"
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
)

type service struct {
	role                     string // "host", "client" or "server"
	config, lock, state, log string
}

func serviceFor(role, explicit string) (service, error) {
	path, err := configPath(role, explicit)
	if err != nil {
		return service{}, err
	}
	base := strings.TrimSuffix(path, ".toml")
	return service{role: role, config: path, lock: base + ".lock", state: base + ".state.json", log: base + ".log"}, nil
}

// command is what the user types for this service, such as "wftp client".
func (s service) command() string {
	if s.role == "host" {
		return "wftp"
	}
	return "wftp " + s.role
}

// state is what a running service reports for "status".
type state struct {
	PID     int         `json:"pid"`
	Started time.Time   `json:"started"`
	Online  bool        `json:"online"`
	Error   string      `json:"error,omitempty"`
	Details [][2]string `json:"details"`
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

// running reports whether a service holds its lock. The system releases the
// lock when the process ends, however it ends.
func running(s service) (bool, error) {
	release, err := acquireLock(s.lock)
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

// serveFunc does the work of a service. It calls report when it becomes ready
// or loses its connection.
type serveFunc func(ctx context.Context, log *slog.Logger, report func(online bool, err error)) error

// foreground runs serve until interrupted, holding the service's lock.
func foreground(s service, details [][2]string, verbose bool, serve serveFunc) error {
	release, err := acquireLock(s.lock)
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
	st := state{PID: os.Getpid(), Started: time.Now(), Details: details}
	report := func(online bool, err error) {
		st.Online, st.Error = online, ""
		if err != nil {
			st.Error = err.Error()
		}
		if werr := writeState(s.state, st); werr != nil {
			log.Warn("write state", "err", werr)
		}
	}
	report(false, nil)
	defer os.Remove(s.state)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err = serve(ctx, log, report); errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// background runs "start --foreground" as a separate process and waits until it
// is ready.
func background(s service, verbose bool) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	logFile, err := os.OpenFile(s.log, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer logFile.Close()
	args := []string{"start", "--foreground", "--config", s.config}
	if s.role != "host" {
		args = append([]string{s.role}, args...)
	}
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
			data, _ := os.ReadFile(s.log)
			return fmt.Errorf("could not start:\n%s", strings.TrimSpace(string(data)))
		case <-time.After(100 * time.Millisecond):
		}
		if st, err := readState(s.state); err == nil && st.PID == cmd.Process.Pid {
			last = st
			if st.Online {
				fmt.Printf("Started the %s in the background.\n", s.role)
				printDetails(st)
				fmt.Printf("Use '%[1]s status' and '%[1]s stop'.\n", s.command())
				return nil
			}
		}
	}
	fmt.Println("Started, but not connected yet. It keeps trying.")
	if last.Error != "" {
		fmt.Println("Last error:", last.Error)
	}
	return nil
}

func printDetails(st state) {
	for _, d := range st.Details {
		fmt.Printf("  %-9s%s\n", d[0]+":", d[1])
	}
}

func printStatus(s service) error {
	up, err := running(s)
	if err != nil {
		return err
	}
	if !up {
		fmt.Printf("The %s is not running. Start it with: %s start\n", s.role, s.command())
		return nil
	}
	st, err := readState(s.state)
	if err != nil {
		return fmt.Errorf("running, but its state cannot be read: %w", err)
	}
	status := "ready"
	if !st.Online {
		status = "NOT connected, retrying"
		if st.Error != "" {
			status += " (" + st.Error + ")"
		}
	}
	fmt.Printf("The %s is running (pid %d, for %s)\n  %-9s%s\n", s.role, st.PID, time.Since(st.Started).Round(time.Second), "Status:", status)
	printDetails(st)
	return nil
}

// stopService stops the background process and reports whether one was running.
func stopService(s service) (bool, error) {
	up, err := running(s)
	if err != nil || !up {
		return false, err
	}
	st, err := readState(s.state)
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
		if up, err := running(s); err != nil || !up {
			_ = os.Remove(s.state)
			return true, err
		}
		time.Sleep(100 * time.Millisecond)
	}
	return true, fmt.Errorf("process %d did not stop", st.PID)
}

func printLog(s service) error {
	file, err := os.Open(s.log)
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

// control handles the commands that are the same for every role.
func control(role, name string, args []string) error {
	fs := newFlags(name)
	cfg := fs.String("config", "", "config file")
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	s, err := serviceFor(role, *cfg)
	if err != nil {
		return err
	}
	switch name {
	case "status":
		return printStatus(s)
	case "logs":
		return printLog(s)
	case "restart":
		// Check the settings first, so a mistake does not leave it stopped.
		if err := roles[role].check(s); err != nil {
			return err
		}
		if role == "client" {
			if c, err := loadClient(s); err == nil && c.PasswordRequired {
				return errors.New("this client needs its password: use 'wftp client stop', then 'wftp client start'")
			}
		}
		if _, err := stopService(s); err != nil {
			return err
		}
		return background(s, false)
	}
	was, err := stopService(s)
	if err != nil {
		return err
	}
	if was {
		fmt.Printf("Stopped the %s.\n", role)
	} else {
		fmt.Printf("The %s is not running.\n", role)
	}
	return nil
}

func configPath(role, explicit string) (string, error) {
	path, err := defaultPath(explicit, role+".toml")
	if err != nil {
		return "", err
	}
	return filepath.Abs(path)
}
