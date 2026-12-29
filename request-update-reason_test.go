package torrent

import (
	"testing"

	"github.com/go-quicktest/qt"

	peerWire "github.com/anacrolix/torrent/internal/peer-wire"
	pp "github.com/anacrolix/torrent/peer_protocol"
)

// A connection to an unchoked peer with every piece, asked for one chunk. The client is
// locked, so nothing requests anything but the test.
func newRejectTestConn(t *testing.T) (*Torrent, *PeerConn) {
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

// A peer that refuses a request isn't asked again for that alone, but is when something changed
// before the update for the refusal ran.
func TestChangeNotHiddenByPendingReject(t *testing.T) {
	for _, changed := range []bool{false, true} {
		tt, c := newRejectTestConn(t)
		qt.Assert(t, qt.IsTrue(c.remoteRejectedRequest(tt.requestIndexToRequest(0))))
		want := 0
		if changed {
			tt.updatePeerRequestsForPiece(0, "test")
			want = 1
		}
		c.maybeUpdateActualRequestState()
		qt.Check(t, qt.Equals(c.wireState.NumRequests(), want), qt.Commentf("changed: %v", changed))
		tt.cl.unlock()
		t.Cleanup(tt.cl.lock) // newNetworkBoundsTestConn unlocks it
	}
}
