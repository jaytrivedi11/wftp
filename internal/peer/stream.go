package peer

import (
	"errors"
	"io"
	"sync"
	"time"

	"github.com/pion/datachannel"
	"github.com/pion/webrtc/v4"
)

const (
	// chunkSize keeps every SCTP message comfortably under the 64 KiB limit.
	chunkSize = 16 * 1024
	// readBufSize must be at least the largest message a peer can send.
	readBufSize = 64 * 1024
	// highWater is how much unsent data we allow to queue in the data channel.
	highWater = 1 << 20
)

// Stream is one data channel to the other peer.
type Stream interface {
	io.ReadWriteCloser
	// SetDeadline bounds pending and future reads and writes; zero removes it.
	SetDeadline(time.Time) error
	// ChannelBinding identifies the encrypted connection carrying the stream.
	// Both ends of a direct connection see the same value.
	ChannelBinding() []byte
	// Label says what the stream is for: SFTPLabel or PortLabel.
	Label() string
}

// stream adapts a detached data channel to Stream, splitting large writes into
// messages and applying simple back-pressure.
type stream struct {
	dc      *webrtc.DataChannel
	raw     datachannel.ReadWriteCloserDeadliner
	binding []byte

	rbuf []byte // backing buffer for messages
	r, w int    // unread window within rbuf

	closeOnce sync.Once
	closed    chan struct{}
}

// openStream detaches an open data channel of pc.
func openStream(pc *webrtc.PeerConnection, dc *webrtc.DataChannel, isHost bool) (*stream, error) {
	raw, err := dc.DetachWithDeadline()
	if err != nil {
		return nil, err
	}
	binding, err := channelBinding(pc, isHost)
	if err != nil {
		_ = dc.Close()
		return nil, err
	}
	return &stream{dc: dc, raw: raw, binding: binding, rbuf: make([]byte, readBufSize), closed: make(chan struct{})}, nil
}

func (s *stream) ChannelBinding() []byte { return s.binding }
func (s *stream) Label() string          { return s.dc.Label() }

func (s *stream) SetDeadline(t time.Time) error {
	if err := s.raw.SetReadDeadline(t); err != nil {
		return err
	}
	return s.raw.SetWriteDeadline(t)
}

func (s *stream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if s.r == s.w {
		n, err := s.raw.Read(s.rbuf)
		if n == 0 {
			if err == nil {
				err = io.EOF
			}
			return 0, err
		}
		s.r, s.w = 0, n
	}
	n := copy(p, s.rbuf[s.r:s.w])
	s.r += n
	return n, nil
}

var errClosed = errors.New("peer: stream closed")

func (s *stream) Write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		for s.dc.BufferedAmount() > highWater {
			select {
			case <-s.closed:
				return total, errClosed
			case <-time.After(2 * time.Millisecond):
			}
		}
		select {
		case <-s.closed:
			return total, errClosed
		default:
		}
		c := p
		if len(c) > chunkSize {
			c = c[:chunkSize]
		}
		n, err := s.raw.Write(c)
		total += n
		if err != nil {
			return total, err
		}
		p = p[len(c):]
	}
	return total, nil
}

func (s *stream) Close() error {
	var err error
	s.closeOnce.Do(func() {
		close(s.closed)
		err = s.raw.Close()
		_ = s.dc.Close()
	})
	return err
}
