package peer

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// SFTPLabel marks a stream that carries SFTP.
const SFTPLabel = "sftp"

const portPrefix = "tcp:"

// statusTimeout bounds the wait for the host to say whether it connected.
const statusTimeout = 15 * time.Second

// PortLabel marks a stream that carries a TCP connection to a port.
func PortLabel(port int) string { return portPrefix + strconv.Itoa(port) }

// PortOf returns the port a label asks for.
func PortOf(label string) (int, bool) {
	v, ok := strings.CutPrefix(label, portPrefix)
	if !ok {
		return 0, false
	}
	port, err := strconv.Atoi(v)
	return port, err == nil && port > 0 && port < 65536
}

// WriteStatus is the host's answer before the data of a port stream: nil means
// connected.
func WriteStatus(w io.Writer, refusal error) error {
	if refusal == nil {
		_, err := w.Write([]byte{0})
		return err
	}
	msg := refusal.Error()
	msg = msg[:min(len(msg), 200)]
	_, err := w.Write(append([]byte{byte(len(msg))}, msg...))
	return err
}

func readStatus(s Stream) error {
	if err := s.SetDeadline(time.Now().Add(statusTimeout)); err != nil {
		return err
	}
	// One byte at a time: what follows belongs to the forwarded connection.
	var n [1]byte
	if _, err := io.ReadFull(s, n[:]); err != nil {
		return fmt.Errorf("no answer from the host (is it up to date?): %w", err)
	}
	if n[0] != 0 {
		msg := make([]byte, n[0])
		if _, err := io.ReadFull(s, msg); err != nil {
			return err
		}
		return errors.New("host: " + string(msg))
	}
	return s.SetDeadline(time.Time{})
}
