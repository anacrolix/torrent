package torrent

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/go-quicktest/qt"

	peerWire "github.com/anacrolix/torrent/internal/peer-wire"
	pp "github.com/anacrolix/torrent/peer_protocol"
)

type testRequestPacer struct {
	limit    int
	takeOver bool
	due      time.Time

	sent  []int            // outstanding, at each request
	asked []RequestedChunk // in TakeOver
}

func (me *testRequestPacer) Sent(_ time.Time, outstanding int) time.Time {
	me.sent = append(me.sent, outstanding)
	return me.due
}

func (me *testRequestPacer) Received(time.Time, int) {}

func (me *testRequestPacer) MaxRequests(time.Time, int) int { return me.limit }

func (me *testRequestPacer) TakeOver(_ time.Time, _ int, chunk RequestedChunk) bool {
	me.asked = append(me.asked, chunk)
	return me.takeOver
}

// A connection to an unchoked peer with every piece, asked for one chunk. The client is
// locked, so nothing requests anything but the test.
func newPacingTestConn(t *testing.T) (*Torrent, *PeerConn) {
	tt, c := newNetworkBoundsTestConn(t, TestingConfig(t), true)
	tt.conns[c] = struct{}{}
	var fast pp.PeerExtensionBits
	fast.SetBit(pp.ExtensionBitFast, true)
	c.wireState.Handshook(fast, peerWire.Handshake{PeerExtensionBytes: fast})
	c.wireState.RecvUnchoke()
	qt.Assert(t, qt.IsNil(c.onPeerSentHaveAll()))
	tt.pieces[0].priority.Raise(PiecePriorityNormal)
	tt.updatePiecePriorityNoRequests(0)
	c.updateRequestsWithReason("test")
	qt.Assert(t, qt.Equals(c.wireState.NumRequests(), 1))
	return tt, c
}

// The pacer sees the requests, and another peer's chunk is taken over when it says so.
func TestRequestPacerTakesOver(t *testing.T) {
	tt, holder := newPacingTestConn(t)
	due := time.Now().Add(time.Hour)
	rs := tt.requestState[0]
	rs.due = due
	tt.requestState[0] = rs

	pacer := &testRequestPacer{limit: 5}
	c := addTestPeerWithEverything(t, tt)
	c.pacing.pacer = pacer
	c.updateRequests()
	qt.Check(t, qt.Equals(c.wireState.NumRequests(), 0))
	qt.Check(t, qt.Equals(holder.wireState.NumRequests(), 1))
	qt.Check(t, qt.IsTrue(c.pacing.waiting))
	qt.Check(t, qt.DeepEquals(pacer.asked, []RequestedChunk{{Sent: rs.when, Due: due}}))

	pacer.takeOver = true
	c.updateRequests()
	qt.Check(t, qt.Equals(c.wireState.NumRequests(), 1))
	qt.Check(t, qt.Equals(holder.wireState.NumRequests(), 0))
	qt.Check(t, qt.DeepEquals(pacer.sent, []int{0}))
}

// Another unchoked peer with every piece, on a torrent whose client is locked.
func addTestPeerWithEverything(t *testing.T, tt *Torrent) *PeerConn {
	ours, theirs := net.Pipe()
	t.Cleanup(func() { theirs.Close() })
	go io.Copy(io.Discard, theirs)
	c := tt.cl.newConnection(ours, newConnectionOpts{network: "test"})
	c.setTorrent(tt)
	c.startMessageWriter()
	t.Cleanup(func() { c.closed.Set() })
	tt.conns[c] = struct{}{}
	var fast pp.PeerExtensionBits
	fast.SetBit(pp.ExtensionBitFast, true)
	c.wireState.Handshook(fast, peerWire.Handshake{PeerExtensionBytes: fast})
	c.wireState.RecvUnchoke()
	qt.Assert(t, qt.IsNil(c.onPeerSentHaveAll()))
	return c
}
