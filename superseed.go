package torrent

import (
	"math/rand/v2"

	g "github.com/anacrolix/generics"
)

// Super-seeding (initial seeding), as described in BEP 16. While enabled and the torrent is
// complete, new peers are not told about every piece we have. Instead each peer is offered a
// single piece at a time, via Have. We only offer the peer another piece once the offered piece is
// seen to be available from some other peer, which means the peer redistributed it. This reduces
// duplicate uploads from the initial seeder while the pieces propagate through the swarm.
//
// Only connections established while super-seeding is active are affected. Connections that
// already know our pieces are left alone, since a Have can't be retracted.

// SetSuperSeeding enables or disables super-seeding for the torrent. It only has an effect while
// we have all the pieces, and only on connections established after it's enabled. Disabling it
// announces all our pieces to the affected peers.
func (t *Torrent) SetSuperSeeding(enabled bool) {
	t.cl.lock()
	defer t.cl.unlock()
	if t.superSeeding == enabled {
		return
	}
	t.superSeeding = enabled
	if enabled {
		return
	}
	for c := range t.conns {
		c.endSuperSeeding()
	}
}

// SuperSeeding returns whether super-seeding is enabled for the torrent.
func (t *Torrent) SuperSeeding() bool {
	t.cl.rLock()
	defer t.cl.rUnlock()
	return t.superSeeding
}

// Whether new connections should be super-seeded.
func (t *Torrent) superSeedingActive() bool {
	return t.superSeeding && t.haveInfo() && t.haveAllPieces()
}

// Stops super-seeding the connection, and tells the peer about all the pieces we have.
func (c *PeerConn) endSuperSeeding() {
	if !c.superSeeding {
		return
	}
	c.superSeeding = false
	c.superSeedOffer = g.None[pieceIndex]()
	for i := range c.t.numPieces() {
		if c.t.pieceComplete(i) {
			c.have(i)
		}
	}
}

// Whether any peer other than c is known to have the piece.
func (t *Torrent) superSeedPieceSeenElsewhere(c *PeerConn, piece pieceIndex) bool {
	for o := range t.conns {
		if o != c && o.peerHasPiece(piece) {
			return true
		}
	}
	return false
}

// Offers pieces to super-seeded peers that have no outstanding offer, or whose offer has been
// redistributed by another peer.
func (t *Torrent) superSeedUpdate() {
	if !t.superSeeding {
		return
	}
	for c := range t.conns {
		if !c.superSeeding || c.closed.IsSet() {
			continue
		}
		if offer := c.superSeedOffer; offer.Ok {
			if !t.superSeedPieceSeenElsewhere(c, offer.Value) {
				continue
			}
		}
		c.superSeedOffer = g.None[pieceIndex]()
		c.superSeedOfferNext()
	}
}

// Picks a piece to offer the peer: one we haven't offered it, that the fewest other peers have or
// have been offered, preferring unoffered pieces. Ties are broken randomly.
func (c *PeerConn) superSeedOfferNext() {
	t := c.t
	n := t.numPieces()
	if n == 0 {
		return
	}
	score := make([]int32, n)
	for o := range t.conns {
		if o == c {
			continue
		}
		if offer := o.superSeedOffer; offer.Ok {
			score[offer.Value]++
		}
	}
	best := -1
	var bestScore int32
	ties := 0
	for i := range n {
		if c.wireState.HaveAnnounced(i) || c.peerHasPiece(i) || !t.pieceComplete(i) {
			continue
		}
		s := score[i] + t.pieces[i].relativeAvailability + int32(len(t.connsWithAllPieces))
		if best == -1 || s < bestScore {
			best, bestScore, ties = i, s, 1
		} else if s == bestScore {
			ties++
			if rand.IntN(ties) == 0 {
				best = i
			}
		}
	}
	if best == -1 {
		return
	}
	c.superSeedOffer = g.Some(pieceIndex(best))
	c.have(best)
}
