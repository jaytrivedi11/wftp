package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"wftp/internal/config"
)

// role describes the settings of the host, the client or the server.
type role struct {
	keys   []string
	create func(path string) error // nil: "wftp start" creates it
	check  func(service) error
	show   func(service) ([][2]string, error)
}

var roles map[string]role

func init() {
	roles = map[string]role{
		"host": {
			keys:  []string{"root", "read_only", "signal", "id", "registration_token", "stun"},
			check: func(s service) error { _, err := loadHost(s); return err },
			show: func(s service) ([][2]string, error) {
				h, err := loadHost(s)
				return [][2]string{{"root", h.Root}, {"read_only", strconv.FormatBool(h.ReadOnly)}, {"signal", h.Signal}, {"id", h.ID},
					{"registration_token", hidden(h.RegistrationToken)}, {"stun", strings.Join(h.STUN, ",")}}, err
			},
		},
		"client": {
			keys:   []string{"port", "listen", "signal", "host", "secret", "device", "password_required", "stun"},
			create: createClient,
			check:  func(s service) error { _, err := loadClient(s); return err },
			show: func(s service) ([][2]string, error) {
				c, err := config.LoadClient(s.config)
				return [][2]string{{"listen", pick(c.Listen, defaultListen)}, {"signal", c.Signal}, {"host", c.Host},
					{"secret", hidden(c.Secret)}, {"device", c.Device},
					{"password_required", strconv.FormatBool(c.PasswordRequired)}, {"stun", strings.Join(c.STUN, ",")}}, err
			},
		},
		"server": {
			keys:   []string{"port", "address", "registration_token", "turn_server", "turn_secret"},
			create: createServer,
			check:  func(s service) error { _, err := loadServer(s); return err },
			show: func(s service) ([][2]string, error) {
				c, err := loadServer(s)
				return [][2]string{{"port", strconv.Itoa(c.Port)}, {"address", c.Address}, {"registration_token", hidden(c.RegistrationToken)},
					{"turn_server", c.TURNServer}, {"turn_secret", hidden(c.TURNSecret)}}, err
			},
		},
	}
}

func hidden(secret string) string {
	if secret == "" {
		return ""
	}
	return "(hidden)"
}

// tomlValue turns what the user typed into the TOML form of key's value.
func tomlValue(key, value string) (string, error) {
	quote := func(v any) (string, error) {
		var b strings.Builder
		err := toml.NewEncoder(&b).Encode(map[string]any{"v": v})
		return strings.TrimSpace(strings.TrimPrefix(b.String(), "v = ")), err
	}
	switch key {
	case "port":
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > 65535 {
			return "", errors.New("port must be a number from 1 to 65535")
		}
		return strconv.Itoa(n), nil
	case "read_only", "password_required":
		on, err := strconv.ParseBool(value)
		if err != nil {
			return "", fmt.Errorf("%s must be true or false", key)
		}
		return strconv.FormatBool(on), nil
	case "stun":
		urls := []string{}
		for _, u := range strings.Split(value, ",") {
			if u = strings.TrimSpace(u); u != "" {
				urls = append(urls, u)
			}
		}
		return quote(urls)
	case "signal":
		if !strings.HasPrefix(value, "ws://") && !strings.HasPrefix(value, "wss://") {
			return "", errors.New("signal must start with ws:// or wss://")
		}
	case "root", "id", "secret", "device":
		if value == "" {
			return "", fmt.Errorf("%s cannot be empty", key)
		}
	case "listen":
		if _, _, err := net.SplitHostPort(value); err != nil {
			return "", errors.New("listen must look like 127.0.0.1:2222")
		}
	case "host":
		if value == "" {
			return "", errors.New("host cannot be empty")
		}
	}
	return quote(value)
}

// setValue changes one setting, keeping the rest of the file and its comments.
func setValue(roleName, path, key, value string) error {
	r := roles[roleName]
	if !slices.Contains(r.keys, key) {
		return fmt.Errorf("unknown setting %q. Settings: %s", key, strings.Join(r.keys, ", "))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	// The client stores its port as part of the listen address.
	if roleName == "client" && key == "port" {
		if _, err := tomlValue(key, value); err != nil {
			return err
		}
		var c config.Client
		if _, err := toml.Decode(string(data), &c); err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		host, _, err := net.SplitHostPort(pick(c.Listen, defaultListen))
		if err != nil {
			host = "127.0.0.1"
		}
		key, value = "listen", net.JoinHostPort(host, value)
	}
	encoded, err := tomlValue(key, value)
	if err != nil {
		return err
	}
	line := key + " = " + encoded
	pattern := regexp.MustCompile(`(?m)^[ \t]*` + key + `[ \t]*=.*$`)
	text := string(data)
	if pattern.MatchString(text) {
		text = pattern.ReplaceAllLiteralString(text, line)
	} else {
		text = strings.TrimRight(text, "\n") + "\n\n" + line + "\n"
	}
	// Never save a file that cannot be read back.
	var any map[string]interface{}
	if _, err := toml.Decode(text, &any); err != nil {
		return fmt.Errorf("could not change %s automatically; edit %s by hand", key, path)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(text), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func cmdConfig(roleName string, args []string) error {
	fs := newFlags("config")
	cfg := fs.String("config", "", "config file")
	plain, err := parse(fs, args, 3)
	if err != nil {
		return err
	}
	s, err := serviceFor(roleName, *cfg)
	if err != nil {
		return err
	}
	r := roles[roleName]
	switch {
	case len(plain) == 0:
		if _, err := os.Stat(s.config); err != nil {
			return fmt.Errorf("not set up yet (no %s)", s.config)
		}
		values, err := r.show(s)
		if err != nil {
			return err
		}
		fmt.Printf("File: %s\n\n", s.config)
		for _, v := range values {
			fmt.Printf("  %-19s= %s\n", v[0], v[1])
		}
		return nil
	case len(plain) == 3 && plain[0] == "set":
		key, value := plain[1], plain[2]
		if r.create != nil {
			if err := r.create(s.config); err != nil {
				return err
			}
		} else if err := r.check(s); err != nil {
			return err
		}
		if key == "root" && roleName == "host" {
			if value, err = filepath.Abs(value); err != nil {
				return err
			}
			if info, err := os.Stat(value); err != nil || !info.IsDir() {
				return fmt.Errorf("%s is not a folder", value)
			}
		}
		if err := setValue(roleName, s.config, key, value); err != nil {
			return err
		}
		fmt.Println("Saved.")
		return hintRestart(s)
	}
	return fmt.Errorf("usage: %s config [set KEY VALUE]", s.command())
}

func hintRestart(s service) error {
	up, err := running(s)
	if up {
		fmt.Printf("Run '%s restart' to apply it.\n", s.command())
	}
	return err
}

// editorCommand is $VISUAL or $EDITOR, else a terminal editor.
func editorCommand() []string {
	if fields := strings.Fields(pick(os.Getenv("VISUAL"), os.Getenv("EDITOR"))); len(fields) > 0 {
		return fields
	}
	if runtime.GOOS == "windows" {
		return []string{"notepad"}
	}
	if _, err := exec.LookPath("nano"); err == nil {
		return []string{"nano"}
	}
	return []string{"vi"}
}

func cmdEdit(roleName string, args []string) error {
	fs := newFlags("edit")
	cfg := fs.String("config", "", "config file")
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	s, err := serviceFor(roleName, *cfg)
	if err != nil {
		return err
	}
	r := roles[roleName]
	if r.create != nil {
		if err := r.create(s.config); err != nil {
			return err
		}
	} else if _, err := os.Stat(s.config); err != nil {
		return fmt.Errorf("not set up yet (no %s). Run 'wftp start'", s.config)
	}
	editor := append(editorCommand(), s.config)
	cmd := exec.Command(editor[0], editor[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("editor %s: %w", editor[0], err)
	}
	if err := r.check(s); err != nil {
		return fmt.Errorf("the file has a problem, edit it again: %w", err)
	}
	return hintRestart(s)
}
