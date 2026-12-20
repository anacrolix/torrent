package torrent

import (
	"testing"

	"github.com/go-quicktest/qt"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

func TestCapacityClampSharesCapacityByPriority(t *testing.T) {
	cl := new(Client)
	cl.init(TestingConfig(t))
	t.Cleanup(func() { cl.Close() })
	f := func() (int64, bool) { return 3, true }
	capacity := storage.TorrentCapacity(&f)
	addTorrent := func(i byte, capacity storage.TorrentCapacity) *Torrent {
		ih := testingTorrentInfoHash
		ih[19] = i
		tor, _ := cl.AddTorrentOpt(AddTorrentOpts{
			InfoHash: ih,
			Storage:  &torrentStorageClient{ts: &torrentStorage{}, capacity: capacity},
		})
		qt.Assert(t, qt.IsNil(tor.setInfoUnlocked(&metainfo.Info{
			Pieces:      make([]byte, 4*20),
			Length:      4,
			PieceLength: 1,
		})))
		return tor
	}
	a := addTorrent(1, capacity)
	b := addTorrent(2, capacity)
	uncapped := addTorrent(3, nil)
	// Lock domains are per Torrent, even when they share a capacity.
	qt.Check(t, qt.Not(qt.Equals(a.domain, b.domain)))
	a.Piece(0).SetPriority(PiecePriorityNormal)
	a.Piece(1).SetPriority(PiecePriorityNormal)
	a.Piece(2).SetPriority(PiecePriorityHigh)
	b.Piece(3).SetPriority(PiecePriorityNow)
	b.Piece(0).SetPriority(PiecePriorityNormal)
	uncapped.Piece(0).SetPriority(PiecePriorityNormal)
	cl.lock()
	defer cl.unlock()
	cl.runCapacityClamp(capacity)
	keptPieces := func(t *Torrent) (ret []pieceIndex) {
		for i := range t.numPieces() {
			if t.piece(i).wantedPriority() != PiecePriorityNone {
				ret = append(ret, i)
			}
		}
		return
	}
	// Now, then High, then the lowest index at Normal across both Torrents.
	qt.Check(t, qt.DeepEquals(keptPieces(a), []pieceIndex{0, 2}))
	qt.Check(t, qt.DeepEquals(keptPieces(b), []pieceIndex{3}))
	qt.Check(t, qt.DeepEquals(keptPieces(uncapped), []pieceIndex{0}))
	// When the capacity is lifted, every wanted piece is kept.
	f = func() (int64, bool) { return 0, false }
	cl.runCapacityClamp(capacity)
	qt.Check(t, qt.DeepEquals(keptPieces(a), []pieceIndex{0, 1, 2}))
	qt.Check(t, qt.DeepEquals(keptPieces(b), []pieceIndex{0, 3}))
}

func TestCapacityClampPrefersStoredData(t *testing.T) {
	var a, b Torrent
	cand := func(t *Torrent, i pieceIndex, prio PiecePriority, complete, partial bool) capacityClampCandidate {
		return capacityClampCandidate{t: t, index: i, priority: prio, complete: complete, partial: partial}
	}
	// Priority beats stored data.
	qt.Check(t, qt.Equals(compareCapacityClampCandidates(
		cand(&a, 5, PiecePriorityHigh, false, false),
		cand(&a, 0, PiecePriorityNormal, true, false)), -1))
	// At the same priority, complete beats partial beats pristine, regardless of index.
	qt.Check(t, qt.Equals(compareCapacityClampCandidates(
		cand(&a, 5, PiecePriorityNormal, true, false),
		cand(&a, 0, PiecePriorityNormal, false, true)), -1))
	qt.Check(t, qt.Equals(compareCapacityClampCandidates(
		cand(&a, 5, PiecePriorityNormal, false, true),
		cand(&b, 0, PiecePriorityNormal, false, false)), -1))
}
