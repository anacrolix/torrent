package torrent

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/go-quicktest/qt"

	"github.com/anacrolix/torrent/internal/testutil"
)

// A net.Conn that ignores deadlines, as WebRTC data channel conns do.
type noDeadlineConn struct {
	net.Conn
}

func (noDeadlineConn) SetDeadline(time.Time) error      { return nil }
func (noDeadlineConn) SetReadDeadline(time.Time) error  { return nil }
func (noDeadlineConn) SetWriteDeadline(time.Time) error { return nil }

// The handshakes timeout must apply to conns that don't support deadlines, so a remote that never
// replies to our handshake can't hold a pending conn forever.
func TestInitiatedHandshakeTimesOutWithoutConnDeadlines(t *testing.T) {
	cfg := TestingConfig(t)
	cfg.HandshakesTimeout = 50 * time.Millisecond
	cl, err := NewClient(cfg)
	qt.Assert(t, qt.IsNil(err))
	defer cl.Close()
	tor, _ := cl.AddTorrentInfoHash(testutil.GreetingMetaInfo().HashInfoBytes())

	ours, theirs := net.Pipe()
	defer ours.Close()
	defer theirs.Close()
	// Take everything we send, and never reply.
	go io.Copy(io.Discard, theirs)

	errCh := make(chan error, 1)
	go func() {
		_, err := cl.initiateProtocolHandshakes(
			context.Background(),
			noDeadlineConn{ours},
			tor,
			false,
			newConnectionOpts{
				outgoing:   true,
				remoteAddr: &net.TCPAddr{IP: net.ParseIP("1.2.3.4"), Port: 1},
				network:    "tcp",
			},
		)
		errCh <- err
	}()
	select {
	case err := <-errCh:
		qt.Check(t, qt.ErrorIs(err, context.DeadlineExceeded))
	case <-time.After(10 * time.Second):
		t.Fatal("handshake didn't time out")
	}
}
