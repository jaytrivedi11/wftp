package main

// The host's commands for who may connect.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"golang.org/x/term"

	"wftp/internal/devices"
	"wftp/internal/pairing"
)

func devicesPath(s service) string { return strings.TrimSuffix(s.config, ".toml") + ".devices.json" }

// hostList loads the host's settings and device list.
func hostList(cfg string) (service, []devices.Device, error) {
	s, err := serviceFor("host", cfg)
	if err != nil {
		return s, nil, err
	}
	if _, err := loadHost(s); err != nil {
		return s, nil, err
	}
	list, err := devices.Load(devicesPath(s))
	return s, list, err
}

// parseExpiry turns "30m", "12h", "7d" or "never" into the time access ends.
func parseExpiry(v string, now time.Time) (time.Time, error) {
	if v == "" || v == "never" {
		return time.Time{}, nil
	}
	var d time.Duration
	var err error
	if days, ok := strings.CutSuffix(v, "d"); ok {
		var n int
		n, err = strconv.Atoi(days)
		if n > 36500 {
			err = errors.New("too long")
		}
		d = time.Duration(n) * 24 * time.Hour
	} else {
		d, err = time.ParseDuration(v)
	}
	if err != nil || d <= 0 {
		return time.Time{}, fmt.Errorf("cannot read the time %q; use for example 30m, 12h, 7d or never", v)
	}
	return now.Add(d), nil
}

// stdin is shared, so that reading one piped line does not swallow the next.
var stdin = bufio.NewReader(os.Stdin)

// readPassword asks without showing what is typed.
func readPassword(prompt string) (string, error) {
	fmt.Fprint(os.Stderr, prompt)
	if fd := int(os.Stdin.Fd()); term.IsTerminal(fd) {
		b, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		return string(b), err
	}
	line, err := stdin.ReadString('\n')
	if line == "" {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func newPassword() (string, error) {
	first, err := readPassword("Password for this device: ")
	if err != nil || first == "" {
		return "", errors.Join(errors.New("no password given"), err)
	}
	again, err := readPassword("Type it again: ")
	if err != nil {
		return "", err
	}
	if first != again {
		return "", errors.New("the passwords are not the same")
	}
	return first, nil
}

// canForward is false where port forwarding has not been built and tried yet.
const canForward = runtime.GOOS == "linux"

// parsePorts turns "22,5900" into a list; "none" is an empty one.
func parsePorts(v string) ([]int, error) {
	if v == "" || v == "none" {
		return nil, nil
	}
	if !canForward {
		return nil, errors.New("port forwarding only works on a Linux host for now")
	}
	var ports []int
	for _, part := range strings.Split(v, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || n < 1 || n > 65535 {
			return nil, fmt.Errorf("cannot read the ports %q; use for example 5900 or 22,5900 or none", v)
		}
		ports = append(ports, n)
	}
	slices.Sort(ports)
	return slices.Compact(ports), nil
}

func portList(ports []int) string {
	if len(ports) == 0 {
		return "none"
	}
	var out []string
	for _, p := range ports {
		out = append(out, strconv.Itoa(p))
	}
	return strings.Join(out, ",")
}

// cleanName makes a name sent by a device safe to show and unique in list.
func cleanName(name string, list []devices.Device) string {
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, name))
	if r := []rune(name); len(r) > 48 {
		name = string(r[:48])
	}
	if name == "" {
		name = "device"
	}
	unique := name
	for i := 2; devices.Find(list, unique) >= 0; i++ {
		unique = fmt.Sprintf("%s-%d", name, i)
	}
	return unique
}

func describe(d devices.Device) (expires, password string) {
	switch {
	case d.Expires.IsZero():
		expires = "never"
	case !d.Active(time.Now()):
		expires = "EXPIRED"
	default:
		expires = d.Expires.Format("2006-01-02 15:04")
	}
	password = "no"
	if d.Password {
		password = "yes"
	}
	return expires, password
}

func cmdAdd(args []string) error {
	fs := newFlags("add")
	cfg := fs.String("config", "", "config file")
	name := fs.String("name", "", "name for the device (default: its own)")
	expires := fs.String("expires", "", "how long it may connect, such as 12h or 7d (default: no limit)")
	withPassword := fs.Bool("password", false, "also require a password (you are asked for it)")
	ports := fs.String("ports", "", "ports of this computer it may reach, such as 5900 for remote desktop (default: none)")
	plain, err := parse(fs, args, 2)
	if err != nil {
		return err
	}
	if len(plain) == 0 {
		return errors.New("usage: wftp add CODE   (the code the device shows)")
	}
	s, list, err := hostList(*cfg)
	if err != nil {
		return err
	}
	h, err := loadHost(s)
	if err != nil {
		return err
	}
	if len(list) >= devices.Max {
		return fmt.Errorf("there are already %d devices; remove one first", len(list))
	}
	d := devices.New()
	if d.Ports, err = parsePorts(*ports); err != nil {
		return err
	}
	if _, err := parseExpiry(*expires, time.Now()); err != nil {
		return err
	}
	if *withPassword {
		password, err := newPassword()
		if err != nil {
			return err
		}
		d.SetPassword(password)
	}
	d.Expires, _ = parseExpiry(*expires, time.Now())
	hostName, _ := os.Hostname()
	grant := pairing.Grant{Name: strings.TrimSuffix(hostName, ".local"), Signal: h.Signal, ID: h.ID, Device: d.ID, Secret: d.Secret,
		STUN: h.STUN, PasswordRequired: d.Password, Expires: d.Expires}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	// A code typed with a space arrives as two arguments.
	err = pairing.Add(ctx, h.Signal, strings.Join(plain, ""), grant, func(theirName string) error {
		list, err := devices.Load(devicesPath(s))
		if err != nil {
			return err
		}
		d.Name = cleanName(pick(*name, theirName), list)
		return devices.Save(devicesPath(s), append(list, d))
	})
	if err != nil {
		return err
	}
	exp, pw := describe(d)
	fmt.Printf("Added %q.\n  Access ends: %s\n  Password:    %s\n  Ports:       %s\n", d.Name, exp, pw, portList(d.Ports))
	if up, err := running(s); err == nil && !up {
		fmt.Println("Sharing is not running. Start it with: wftp start")
	}
	return nil
}

func cmdDevices(args []string) error {
	fs := newFlags("devices")
	cfg := fs.String("config", "", "config file")
	if _, err := parse(fs, args, 0); err != nil {
		return err
	}
	_, list, err := hostList(*cfg)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		fmt.Println("No devices can connect. Add one with: wftp add CODE")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "NAME\tACCESS ENDS\tPASSWORD\tADDED\tPORTS\tID")
	for _, d := range list {
		exp, pw := describe(d)
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", d.Name, exp, pw, d.Added.Format("2006-01-02"), portList(d.Ports), d.ID)
	}
	return w.Flush()
}

func cmdAccess(args []string) error {
	fs := newFlags("access")
	cfg := fs.String("config", "", "config file")
	expires := fs.String("expires", "", "such as 12h, 7d or never")
	withPassword := fs.Bool("password", false, "require a new password")
	noPassword := fs.Bool("no-password", false, "stop requiring a password")
	ports := fs.String("ports", "", "ports it may reach, such as 5900, or none")
	plain, err := parse(fs, args, 1)
	if err != nil {
		return err
	}
	if len(plain) == 0 || (*expires == "" && *ports == "" && !*withPassword && !*noPassword) || (*withPassword && *noPassword) {
		return errors.New("usage: wftp access NAME [--expires 7d|never] [--password | --no-password] [--ports 5900|none]")
	}
	s, list, err := hostList(*cfg)
	if err != nil {
		return err
	}
	i := devices.Find(list, plain[0])
	if i < 0 {
		return fmt.Errorf("no device called %q. See 'wftp devices'", plain[0])
	}
	if *expires != "" {
		if list[i].Expires, err = parseExpiry(*expires, time.Now()); err != nil {
			return err
		}
	}
	if *ports != "" {
		if list[i].Ports, err = parsePorts(*ports); err != nil {
			return err
		}
	}
	if *withPassword {
		password, err := newPassword()
		if err != nil {
			return err
		}
		list[i].SetPassword(password)
	}
	if *noPassword {
		list[i].SetPassword("")
	}
	if err := devices.Save(devicesPath(s), list); err != nil {
		return err
	}
	exp, pw := describe(list[i])
	fmt.Printf("%s: access ends %s, password %s, ports %s.\n", list[i].Name, exp, pw, portList(list[i].Ports))
	if *withPassword {
		fmt.Println("On that device, tick 'Ask for a password' in Edit host, or run: wftp client config set password_required true")
	}
	return nil
}

func cmdRemove(args []string) error {
	fs := newFlags("remove")
	cfg := fs.String("config", "", "config file")
	plain, err := parse(fs, args, 1)
	if err != nil {
		return err
	}
	if len(plain) == 0 {
		return errors.New("usage: wftp remove NAME")
	}
	s, list, err := hostList(*cfg)
	if err != nil {
		return err
	}
	i := devices.Find(list, plain[0])
	if i < 0 {
		return fmt.Errorf("no device called %q. See 'wftp devices'", plain[0])
	}
	name := list[i].Name
	if err := devices.Save(devicesPath(s), append(list[:i], list[i+1:]...)); err != nil {
		return err
	}
	fmt.Printf("Removed %s. It is disconnected within a second.\n", name)
	return nil
}
