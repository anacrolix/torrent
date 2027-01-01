package torrent

import (
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/go-quicktest/qt"

	peerWire "github.com/anacrolix/torrent/internal/peer-wire"
	"github.com/anacrolix/torrent/internal/testutil"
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
	return addTestPeer(t, tt, true)
}

// The same, with or without the fast extension.
func addTestPeer(t *testing.T, tt *Torrent, fast bool) *PeerConn {
	ours, theirs := net.Pipe()
	t.Cleanup(func() { theirs.Close() })
	go io.Copy(io.Discard, theirs)
	c := tt.cl.newConnection(ours, newConnectionOpts{network: "test"})
	c.setTorrent(tt)
	c.startMessageWriter()
	t.Cleanup(func() { c.closed.Set() })
	tt.conns[c] = struct{}{}
	var bits pp.PeerExtensionBits
	bits.SetBit(pp.ExtensionBitFast, fast)
	c.wireState.Handshook(bits, peerWire.Handshake{PeerExtensionBytes: bits})
	c.wireState.RecvUnchoke()
	qt.Assert(t, qt.IsNil(c.onPeerSentHaveAll()))
	return c
}

func wantPieces(tt *Torrent, prio PiecePriority, pieces ...pieceIndex) {
	for _, i := range pieces {
		tt.pieces[i].priority.Raise(prio)
		tt.updatePiecePriorityNoRequests(i)
	}
}

// A connection with this pacer, including its timer.
func addPacedTestPeer(t *testing.T, tt *Torrent, pacer RequestPacer, fast bool) *PeerConn {
	c := addTestPeer(t, tt, fast)
	c.pacing.pacer = pacer
	c.updateRequestsTimer = nil
	c.initUpdateRequestsTimer()
	return c
}

// Unlocks the client until cond, which is called with it locked, or the time is up.
func waitUnlocked(tt *Torrent, limit time.Duration, cond func() bool) bool {
	for end := time.Now().Add(limit); time.Now().Before(end); {
		if cond() {
			return true
		}
		tt.cl.unlock()
		time.Sleep(5 * time.Millisecond)
		tt.cl.lock()
	}
	return cond()
}

// Retries go on after the peer refused a chunk, but not for that chunk. Something else that happens
// has it asked again.
func TestRequestPacerRetryAfterReject(t *testing.T) {
	tt, holder := newPacingTestConn(t) // has chunk 0
	pacer := &testRequestPacer{limit: 5}
	c := addPacedTestPeer(t, tt, pacer, true)
	wantPieces(tt, PiecePriorityNormal, 1)
	c.updateRequestsWithReason("test")
	requested := func(r RequestIndex) bool { return c.requestIndexes().Requests.Contains(r) }
	qt.Assert(t, qt.IsTrue(requested(1)))

	qt.Assert(t, qt.IsTrue(c.remoteRejectedRequest(tt.requestIndexToRequest(1))))
	asked := len(pacer.asked)
	qt.Check(t, qt.IsFalse(waitUnlocked(tt, 3*requestPacerRetryInterval, func() bool { return requested(1) })))
	qt.Check(t, qt.IsTrue(len(pacer.asked) > asked))

	pacer.takeOver = true
	qt.Check(t, qt.IsTrue(waitUnlocked(tt, 10*time.Second, func() bool { return requested(0) })))
	qt.Check(t, qt.Equals(holder.wireState.NumRequests(), 0))
	qt.Check(t, qt.IsFalse(requested(1)))

	c.updateRequestsWithReason("test")
	qt.Check(t, qt.IsTrue(requested(1)))
}

// A peer that lost all its requests to another one doesn't take them back at once, but it looks
// again later: the other one may go silent.
func TestRequestPacerRetryAfterCancel(t *testing.T) {
	for _, fast := range []bool{true, false} {
		t.Run(fmt.Sprintf("Fast=%v", fast), func(t *testing.T) {
			tt, first := newPacingTestConn(t)
			tt.cancelRequest(0)
			first.needRequestUpdate = ""
			delete(tt.conns, first)

			c := addPacedTestPeer(t, tt, &testRequestPacer{limit: 5, takeOver: true}, fast)
			wantPieces(tt, PiecePriorityNormal, 1)
			c.updateRequestsWithReason("test")
			qt.Assert(t, qt.Equals(c.wireState.NumRequests(), 2))

			other := addTestPeerWithEverything(t, tt) // no timer
			other.pacing.pacer = &testRequestPacer{limit: 5, takeOver: true}
			other.updateRequestsWithReason("test")
			qt.Assert(t, qt.Equals(other.wireState.NumRequests(), 2))
			c.maybeUpdateActualRequestState()
			qt.Assert(t, qt.Equals(c.wireState.NumRequests(), 0))
			if fast {
				for r := range RequestIndex(2) {
					qt.Assert(t, qt.IsTrue(c.remoteRejectedRequest(tt.requestIndexToRequest(r))))
					c.maybeUpdateActualRequestState()
				}
				qt.Assert(t, qt.Equals(c.wireState.NumRequests(), 0))
			}
			qt.Check(t, qt.IsTrue(waitUnlocked(tt, 10*time.Second, func() bool {
				return c.wireState.NumRequests() == 2
			})))
		})
	}
}

// Before is counted in the order chunks are requested in, also when a later readahead piece comes
// first in the piece order because part of it has arrived.
func TestRequestedChunkBefore(t *testing.T) {
	cl, err := NewClient(TestingConfig(t))
	qt.Assert(t, qt.IsNil(err))
	t.Cleanup(func() { cl.Close() })
	spec := TorrentSpecFromMetaInfo(testutil.GreetingMetaInfo())
	spec.ChunkSize = 2
	tt, _, err := cl.AddTorrentSpec(spec)
	qt.Assert(t, qt.IsNil(err))
	waitFor(t, "the initial checks", func() bool {
		for i := range tt.NumPieces() {
			if s := tt.Piece(i).State(); !s.Ok || s.Checking || s.Hashing || s.QueuedForHash {
				return false
			}
		}
		return true
	})
	cl.lock()
	t.Cleanup(cl.unlock)
	// Piece 0 has chunks 0 to 2 and piece 1 has 3 to 5, of which the first has arrived.
	wantPieces(tt, PiecePriorityReadahead, 0, 1)
	tt.dirtyChunks.Add(3)
	tt.updatePieceRequestOrderPiece(1)
	holder := addTestPeerWithEverything(t, tt)
	holder.peakRequests = 50
	holder.updateRequestsWithReason("test")
	qt.Assert(t, qt.Equals(holder.wireState.NumRequests(), 5))

	pacer := &testRequestPacer{limit: 5, takeOver: true}
	c := addTestPeerWithEverything(t, tt)
	c.pacing.pacer = pacer
	var requested []RequestIndex
	c.callbacks.SentRequest = append(c.callbacks.SentRequest, func(e PeerRequestEvent) {
		requested = append(requested, tt.requestIndexFromRequest(e.Request))
	})
	c.updateRequestsWithReason("test")
	qt.Check(t, qt.DeepEquals(requested, []RequestIndex{0, 1, 2, 4, 5}))
	var before []int
	for _, chunk := range pacer.asked {
		before = append(before, chunk.Before)
	}
	qt.Check(t, qt.DeepEquals(before, []int{0, 1, 2, 3, 4}))
}
