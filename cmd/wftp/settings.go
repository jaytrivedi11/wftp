package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"wftp/internal/config"
)

var keys = []string{"root", "read_only", "signal", "id", "secret", "registration_token", "stun"}

// tomlValue turns what the user typed into the TOML form of key's value.
func tomlValue(key, value string) (string, error) {
	quote := func(v any) (string, error) {
		var b strings.Builder
		err := toml.NewEncoder(&b).Encode(map[string]any{"v": v})
		return strings.TrimSpace(strings.TrimPrefix(b.String(), "v = ")), err
	}
	switch key {
	case "read_only":
		on, err := strconv.ParseBool(value)
		if err != nil {
			return "", errors.New("read_only must be true or false")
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
	case "root", "id", "secret":
		if value == "" {
			return "", fmt.Errorf("%s cannot be empty", key)
		}
	case "registration_token":
	default:
		return "", fmt.Errorf("unknown setting %q. Settings: %s", key, strings.Join(keys, ", "))
	}
	return quote(value)
}

// setValue changes one setting, keeping the rest of the file and its comments.
func setValue(path, key, value string) error {
	encoded, err := tomlValue(key, value)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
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
	var h config.Host
	if _, err := toml.Decode(text, &h); err != nil {
		return fmt.Errorf("could not change %s automatically; use 'wftp edit'", key)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(text), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func cmdConfig(args []string) error {
	fs := newFlags("config")
	cfg := fs.String("config", "", "config file")
	plain, err := parse(fs, args, 3)
	if err != nil {
		return err
	}
	f, err := filesFor(*cfg)
	if err != nil {
		return err
	}
	switch {
	case len(plain) == 0:
		h, err := load(f)
		if err != nil {
			return err
		}
		token := ""
		if h.RegistrationToken != "" {
			token = "(set)"
		}
		fmt.Printf("File: %s\n\n  root               = %s\n  read_only          = %t\n  signal             = %s\n  id                 = %s\n  secret             = (hidden)\n  registration_token = %s\n  stun               = %s\n",
			f.config, h.Root, h.ReadOnly, h.Signal, h.ID, token, strings.Join(h.STUN, ","))
		return nil
	case len(plain) == 3 && plain[0] == "set":
		key, value := plain[1], plain[2]
		if _, err := load(f); err != nil {
			return err
		}
		if key == "root" {
			if value, err = filepath.Abs(value); err != nil {
				return err
			}
			if info, err := os.Stat(value); err != nil || !info.IsDir() {
				return fmt.Errorf("%s is not a folder", value)
			}
		}
		if err := setValue(f.config, key, value); err != nil {
			return err
		}
		fmt.Println("Saved.")
		return hintRestart(f)
	}
	return errors.New("usage: wftp config [set KEY VALUE]")
}

func hintRestart(f hostFiles) error {
	up, err := running(f)
	if up {
		fmt.Println("Run 'wftp restart' to apply it.")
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

func cmdEdit(args []string) error {
	fs := newFlags("edit")
	cfg := fs.String("config", "", "config file")
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	f, err := filesFor(*cfg)
	if err != nil {
		return err
	}
	if _, err := os.Stat(f.config); err != nil {
		return fmt.Errorf("not set up yet (no %s). Run 'wftp start'", f.config)
	}
	editor := append(editorCommand(), f.config)
	cmd := exec.Command(editor[0], editor[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("editor %s: %w", editor[0], err)
	}
	if _, err := load(f); err != nil {
		return fmt.Errorf("the file has a problem, run 'wftp edit' again: %w", err)
	}
	return hintRestart(f)
}
