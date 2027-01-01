package torrent

import (
	"bytes"
	"cmp"
	"slices"
	"sync/atomic"

	"github.com/anacrolix/torrent/storage"
	typedRoaring "github.com/anacrolix/torrent/typed-roaring"
)

// Torrents whose storage shares a storage.TorrentCapacity. The capacity is shared out through
// piece priorities: Client.runCapacityClamp works out which wanted pieces fit, and the rest are
// treated as PiecePriorityNone until they fit.
type capacityGroup struct {
	// A clamp run is queued and hasn't started yet.
	pending atomic.Bool
}

// Returns the group for capacity c, making it if needed. Must be in exclusive mode.
func (cl *Client) capacityGroup(c storage.TorrentCapacity) *capacityGroup {
	cl.assertExclusive()
	if grp, ok := cl.capacityGroups[c]; ok {
		return grp
	}
	if cl.capacityGroups == nil {
		cl.capacityGroups = make(map[storage.TorrentCapacity]*capacityGroup)
	}
	grp := &capacityGroup{}
	cl.capacityGroups[c] = grp
	return grp
}

// Called once storage is open, in exclusive mode. Pieces of a Torrent with a storage capacity are
// clamped until the first clamp run says which fit, so nothing is requested past the capacity.
func (t *Torrent) initCapacityClamp() {
	t.capacityKept = typedRoaring.Bitmap[pieceIndex]{}
	c := t.storage.Capacity
	if c == nil {
		t.capacityClamped = false
		return
	}
	t.cl.capacityGroup(c)
	_, t.capacityClamped = (*c)()
	t.queueCapacityClamp()
}

// The piece's priority from piece, file and reader priorities, or PiecePriorityNone if it doesn't
// fit within the Torrent's storage capacity.
func (p Piece) wantedPriority() PiecePriority {
	prio := p.purePriority()
	if prio != PiecePriorityNone && p.t.capacityClamped && !p.t.capacityKept.Contains(p.Index()) {
		return PiecePriorityNone
	}
	return prio
}

// Queues a clamp run for the Torrent's storage capacity, if it has one. Safe in domain or exclusive
// mode. Runs are coalesced: at most one is waiting at a time, and it sees every change made before
// it starts.
func (t *Torrent) queueCapacityClamp() {
	if t.storage == nil || t.storage.Capacity == nil {
		return
	}
	cl := t.cl
	if cl.capacityClampRunning {
		// Only set in exclusive mode. The run is changing priorities itself.
		return
	}
	c := t.storage.Capacity
	grp := cl.capacityGroups[c]
	if grp == nil || !grp.pending.CompareAndSwap(false, true) {
		return
	}
	// The run needs exclusive mode, and the caller may hold the Client lock in either mode, so it
	// can't run here or on unlock (deferred actions may not add more deferred actions).
	go func() {
		cl.lock()
		defer cl.unlock()
		grp.pending.Store(false)
		if cl.closed.IsSet() {
			return
		}
		cl.runCapacityClamp(c)
	}()
}

type capacityClampCandidate struct {
	t        *Torrent
	index    pieceIndex
	priority PiecePriority
	complete bool
	partial  bool
}

// Highest priority first. At the same priority, pieces whose data is already in storage go first,
// so the cutoff keeps what we have rather than evicting it to fetch something else: complete, then
// partial, then pristine. Availability isn't used, since it changes with every peer and would move
// the cutoff, causing storage churn. Pieces that fit are still requested rarest first by the piece
// request order.
func compareCapacityClampCandidates(a, b capacityClampCandidate) int {
	if c := cmp.Compare(b.priority, a.priority); c != 0 {
		return c
	}
	if a.complete != b.complete {
		if a.complete {
			return -1
		}
		return 1
	}
	if a.partial != b.partial {
		if a.partial {
			return -1
		}
		return 1
	}
	if c := cmp.Compare(a.index, b.index); c != 0 {
		return c
	}
	aih := a.t.canonicalShortInfohash()
	bih := b.t.canonicalShortInfohash()
	return bytes.Compare(aih[:], bih[:])
}

// Works out which wanted pieces fit within storage capacity c across every Torrent that shares it,
// and updates the priorities of pieces that moved across the cutoff. Must be in exclusive mode.
func (cl *Client) runCapacityClamp(c storage.TorrentCapacity) {
	cl.assertExclusive()
	cl.capacityClampRunning = true
	defer func() { cl.capacityClampRunning = false }()
	var ts []*Torrent
	for t := range cl.torrents {
		if t.closed.IsSet() || t.storage == nil || t.storage.Capacity != c || !t.haveInfo() {
			continue
		}
		ts = append(ts, t)
	}
	capacity, capped := (*c)()
	kept := make(map[*Torrent]*typedRoaring.Bitmap[pieceIndex], len(ts))
	for _, t := range ts {
		kept[t] = &typedRoaring.Bitmap[pieceIndex]{}
	}
	if capped {
		var cands []capacityClampCandidate
		for _, t := range ts {
			for i := range t.numPieces() {
				p := t.piece(i)
				prio := p.purePriority()
				if prio == PiecePriorityNone {
					continue
				}
				cands = append(cands, capacityClampCandidate{
					t:        t,
					index:    i,
					priority: prio,
					complete: t.pieceComplete(i),
					partial:  t.piecePartiallyDownloaded(i),
				})
			}
		}
		slices.SortFunc(cands, compareCapacityClampCandidates)
		left := capacity
		for _, cand := range cands {
			// Like the old request-time accounting, every piece costs a full piece length.
			pieceLength := cand.t.info.PieceLength
			if left < pieceLength {
				break
			}
			left -= pieceLength
			kept[cand.t].Add(cand.index)
		}
	}
	for _, t := range ts {
		newKept := kept[t]
		var changed typedRoaring.Bitmap[pieceIndex]
		if t.capacityClamped != capped {
			changed.AddRange(0, uint64(t.numPieces()))
		} else {
			changed = t.capacityKept.Clone()
			changed.Xor(&newKept.Bitmap)
		}
		t.capacityClamped = capped
		t.capacityKept = *newKept
		changed.Iterate(func(i pieceIndex) bool {
			t.updatePiecePriority(i, "capacity clamp")
			return true
		})
	}
}
