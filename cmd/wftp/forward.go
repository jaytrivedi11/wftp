package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"wftp/internal/pipe"
)

// cmdForward makes a port of the host reachable on this computer.
func cmdForward(args []string) error {
	fs := newFlags("client forward")
	cfg := fs.String("config", "", "config file")
	local := fs.Int("local", 0, "port to open on this computer (default: the same)")
	plain, err := parse(fs, args, 1)
	if err != nil {
		return err
	}
	var port int
	if len(plain) == 1 {
		port, _ = strconv.Atoi(plain[0])
	}
	if port < 1 || port > 65535 || *local < 0 || *local > 65535 {
		return errors.New("usage: wftp client forward PORT [--local N]")
	}
	if *local == 0 {
		*local = port
	}
	s, err := serviceFor("client", *cfg)
	if err != nil {
		return err
	}
	c, err := loadClient(s)
	if err != nil {
		return err
	}
	password := os.Getenv("WFTP_PASSWORD")
	if c.PasswordRequired && password == "" {
		if password, err = readPassword("Password: "); err != nil || password == "" {
			return errors.Join(errors.New("no password given"), err)
		}
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	client := newPeerClient(c, password, false, log)
	defer client.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Fail now, rather than on first use, if the host will not allow it.
	probe, err := client.OpenPort(ctx, port)
	// A device added a moment ago is not yet known to the signaling server.
	for i := 0; i < 5 && err != nil && strings.Contains(err.Error(), "signaling refused"); i++ {
		time.Sleep(time.Second)
		probe, err = client.OpenPort(ctx, port)
	}
	if err != nil {
		return err
	}
	_ = probe.Close()

	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(*local)))
	if err != nil {
		return err
	}
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	fmt.Printf("127.0.0.1:%d now reaches port %d on the host. Ctrl+C to stop.\n", *local, port)
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go func() {
			stream, err := client.OpenPort(ctx, port)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				_ = conn.Close()
				return
			}
			pipe.Both(conn, stream)
		}()
	}
}
