// Command wftp shares a folder over WebRTC and connects to shared folders.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const usage = `wftp - share a folder and reach it from anywhere over SFTP on WebRTC

On the computer with the files:
  wftp start [folder]        share a folder in the background (sets up on first run)
  wftp status                show whether it is running and connected
  wftp stop                  stop sharing
  wftp restart               apply changed settings
  wftp pair                  print the pairing code for the app
  wftp logs                  show the log

Settings:
  wftp config                show settings (the secret is hidden)
  wftp config set KEY VALUE  change one: root, read_only, signal, id, secret,
                             registration_token, stun
  wftp edit                  open the settings file in your editor

On the computer you connect from (without the desktop app):
  wftp connect               local SFTP server for Cyberduck and similar

Other:
  wftp init [folder]         set up without starting
  wftp version
  wftp help

Run "wftp <command> -h" for a command's options.
`

var commands = map[string]func([]string) error{
	"init":    cmdInit,
	"start":   cmdStart,
	"status":  cmdStatus,
	"stop":    cmdStop,
	"restart": cmdRestart,
	"pair":    cmdPair,
	"logs":    cmdLogs,
	"config":  cmdConfig,
	"edit":    cmdEdit,
	"connect": cmdConnect,
}

func main() {
	args := os.Args[1:]
	if len(args) == 0 {
		fmt.Print(usage)
		return
	}
	switch args[0] {
	case "help", "-h", "--help":
		fmt.Print(usage)
		return
	case "version", "--version":
		fmt.Println("wftp", version)
		return
	}
	run, ok := commands[args[0]]
	if !ok {
		fmt.Fprintf(os.Stderr, "wftp: unknown command %q. Run 'wftp help'.\n", args[0])
		os.Exit(2)
	}
	if err := run(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, "wftp:", err)
		os.Exit(1)
	}
}

type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

func newFlags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet("wftp "+name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "Options of %s:\n", fs.Name())
		fs.SetOutput(os.Stderr)
		fs.PrintDefaults()
		fs.SetOutput(io.Discard)
	}
	return fs
}

// parse accepts options before and after the plain arguments, and returns the
// plain arguments, of which there may be at most max.
func parse(fs *flag.FlagSet, args []string, max int) ([]string, error) {
	var plain []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if args = fs.Args(); len(args) == 0 {
			break
		}
		plain = append(plain, args[0])
		args = args[1:]
	}
	if len(plain) > max {
		return nil, fmt.Errorf("unexpected argument %q", plain[max])
	}
	return plain, nil
}

func pick(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
