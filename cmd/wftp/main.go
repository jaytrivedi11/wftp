// Command wftp shares a folder over WebRTC and connects to shared folders.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"wftp/internal/config"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const usage = `wftp - share a folder and reach it from anywhere over SFTP on WebRTC

There are three parts. Each has the same commands:

  wftp <command>          the host: the computer with the files
  wftp client <command>   the computer you connect from (without the desktop app)
  wftp server <command>   the signaling server that introduces them

Commands:
  start                   run in the background
  stop, restart, status
  logs                    show the log
  config                  show settings (secrets are hidden)
  config set KEY VALUE    change one setting
  edit                    open the settings file in your editor

Host:
  wftp start [folder]     share a folder (sets up on first run)
  wftp add CODE           let the device showing CODE connect
                          [--expires 7d] [--password] [--ports 5900]
                          (default: none of these)
  wftp devices            who can connect
  wftp access NAME        change --expires, --password or --ports
  wftp remove NAME        take access away
  wftp init [folder]      set up without starting
  settings: root, read_only, signal, id, registration_token, stun

Client:
  wftp client add         show a code for the host to add this device
  wftp client start       local SFTP server for Cyberduck and similar
  wftp client password    print the password for your SFTP app
  wftp client forward N   reach port N of the host here (Linux hosts)
  settings: port, listen, signal, host, password_required, stun

Server:
  wftp server start       default port 8070
  settings: port, address, registration_token, turn_server, turn_secret

Options: "start --port N" (client and server). Run "wftp <command> -h" for more.
`

// commandsFor lists what can follow "wftp", "wftp client" or "wftp server".
func commandsFor(role string) map[string]func([]string) error {
	m := map[string]func([]string) error{
		"config": func(a []string) error { return cmdConfig(role, a) },
		"edit":   func(a []string) error { return cmdEdit(role, a) },
	}
	for _, name := range []string{"status", "stop", "restart", "logs"} {
		m[name] = func(a []string) error { return control(role, name, a) }
	}
	switch role {
	case "host":
		m["init"], m["start"], m["connect"] = cmdInit, cmdStart, cmdConnect
		m["add"], m["devices"], m["access"], m["remove"] = cmdAdd, cmdDevices, cmdAccess, cmdRemove
	case "client":
		m["add"], m["start"], m["password"] = clientAdd, clientStart, clientPassword
		m["forward"] = cmdForward
	case "server":
		m["start"] = serverStart
	}
	return m
}

func main() {
	args := os.Args[1:]
	role := "host"
	if len(args) > 0 {
		switch args[0] {
		case "client", "server", "host":
			role, args = args[0], args[1:]
		}
	}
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
	run, ok := commandsFor(role)[args[0]]
	if !ok {
		fmt.Fprintf(os.Stderr, "wftp: unknown command %q. Run 'wftp help'.\n", strings.Join(os.Args[1:], " "))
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

func defaultPath(explicit, name string) (string, error) { return config.Path(explicit, name) }

func pick(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
