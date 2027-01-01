package torrent

import (
	"time"

	g "github.com/anacrolix/generics"
)

// RequestPacer decides how much one peer is asked for, and when it takes over chunks that another
// peer has been asked for. See ClientConfig.NewRequestPacer.
//
// All methods are called with the Client locked: they must be quick, and must not call into the
// Client or anything that belongs to it. Outstanding is always the number of requests the peer has
// yet to answer, without those that were cancelled.
type RequestPacer interface {
	// A request is being sent to the peer, behind the outstanding ones. Returns when its chunk is
	// expected, for TakeOver.
	Sent(now time.Time, outstanding int) (due time.Time)
	// A chunk of this many bytes came from the peer, wanted or not.
	Received(now time.Time, length int)
	// The most requests to have outstanding. It's asked before each update of the peer's requests,
	// and the next one comes when half of them are answered, at the latest.
	MaxRequests(now time.Time, outstanding int) int
	// Whether the peer should be asked for a chunk instead of the one that has been already.
	TakeOver(now time.Time, outstanding int, chunk RequestedChunk) bool
}

// RequestedChunk is a chunk that a peer has been asked for, and that another one could take over.
type RequestedChunk struct {
	// When the peer was asked.
	Sent time.Time
	// What Sent of that peer's RequestPacer returned.
	Due time.Time
	// How many chunks that haven't arrived, and that the peer being considered has, are wanted before
	// this one.
	Before int
}

// While a peer could take more requests and there are only those of others, it's considered again
// this often whether to take over one of them.
const requestPacerRetryInterval = 100 * time.Millisecond

const peerUpdateRequestsPacingReason updateRequestReason = "request pacing"

// A PeerConn's side of its RequestPacer. The zero value is for a client without one.
type requestPacing struct {
	pacer RequestPacer
	// What the pacer allowed at the last update. Kept, because it mustn't change during an update.
	limit maxRequests
	// The last update passed over chunks that the peer could be asked for later.
	waiting bool
	// Chunks the peer refused since the last update that had another reason than that or a retry. A
	// retry doesn't ask for them again.
	rejected map[RequestIndex]struct{}
}

func (me *requestPacing) enabled() bool {
	return me.pacer != nil
}

func (p *PeerConn) updateRequestPacingLimit() {
	limit := p.pacing.pacer.MaxRequests(time.Now(), p.wireState.NumRequests())
	p.pacing.limit = max(1, min(limit, p.PeerMaxRequests, maxLocalToRemoteRequests))
}

// Whether this peer should take over a request another one has, for a chunk with this many missing
// ones wanted before it.
func (p *PeerConn) pacerTakesOver(r RequestIndex, before int) bool {
	rs := p.t.requestState[r]
	return p.pacing.pacer.TakeOver(time.Now(), p.wireState.NumRequests(), RequestedChunk{
		Sent: rs.when, Due: rs.due, Before: before,
	})
}

func (me *requestPacing) onRejected(r RequestIndex) {
	if !me.enabled() {
		return
	}
	g.MakeMapIfNil(&me.rejected)
	me.rejected[r] = struct{}{}
}

// Whether a wanted chunk can't be requested from the peer for now, whoever else was asked for it.
func (p *PeerConn) pacingMustSkip(r RequestIndex) bool {
	if _, ok := p.pacing.rejected[r]; ok {
		return true
	}
	// Can't re-request while awaiting acknowledgement.
	cancelled := &p.requestIndexes().Cancelled
	return !cancelled.IsEmpty() && cancelled.Contains(r)
}

// Look again later if there's room for requests now. Nothing else would: the chunks that are left
// are with other peers, which may have gone silent.
func (p *PeerConn) retryRequestPacing() {
	if p.updateRequestsTimer == nil || p.closed.IsSet() {
		return
	}
	if p.pacing.waiting && p.wireState.NumRequests() < p.pacing.limit {
		p.updateRequestsTimer.Reset(requestPacerRetryInterval)
	}
}

func (p *PeerConn) requestPacingTimerFunc() {
	p.locker().Lock()
	defer p.locker().Unlock()
	if p.closed.IsSet() {
		return
	}
	p.onNeedUpdateRequests(peerUpdateRequestsPacingReason)
}
