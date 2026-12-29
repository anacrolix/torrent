package torrent

import (
	"math"
	"testing"
	"time"

	"github.com/go-quicktest/qt"
)

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func usefulChunks(t *Torrent) int64 {
	stats := t.Stats()
	return stats.ChunksReadUseful.Int64()
}

// Part of a complete piece is forgotten: the piece is incomplete with the rest of its chunks
// still there, and fetching the forgotten chunk alone completes it again.
func TestForgetChunksOfCompletePiece(t *testing.T) {
	seeder, lt := newGreetingSeederAndLeecher(t)
	lt.DownloadAll()
	lt.AddClientPeer(seeder)
	p := lt.Piece(0)
	// All of them, or chunks of other pieces would be counted below. And file storage renames the
	// file when its last piece completes, which must not overlap with forgetting part of it.
	waitFor(t, "every piece to complete", func() bool {
		for i := range lt.NumPieces() {
			if !lt.Piece(i).State().Complete {
				return false
			}
		}
		return true
	})
	before := usefulChunks(lt)

	// What the Client makes of the piece by the time storage is asked to let go.
	var released, complete, firstArrived, secondArrived bool
	// Its check may still be finishing.
	waitFor(t, "the chunk to be forgotten", func() bool {
		return p.ForgetChunks(0, 2, func() {
			released = true
			complete = lt.pieceComplete(0)
			firstArrived = lt.piece(0).chunkIndexDirty(0)
			secondArrived = lt.piece(0).chunkIndexDirty(1)
		})
	})
	qt.Check(t, qt.IsTrue(released))
	qt.Check(t, qt.IsFalse(complete))
	qt.Check(t, qt.IsFalse(firstArrived))
	qt.Check(t, qt.IsTrue(secondArrived))

	// It's wanted, so its first chunk comes back and the piece passes its check again. The seeder
	// drops a leecher that has everything, maybe only now, so keep adding it.
	waitFor(t, "the piece to complete again", func() bool {
		lt.AddClientPeer(seeder)
		return p.State().Complete
	})
	qt.Check(t, qt.Equals(usefulChunks(lt)-before, int64(1)))
}

// Chunks of a piece that isn't complete are forgotten, and only they are fetched again.
func TestForgetChunksOfPartialPiece(t *testing.T) {
	seeder, lt := newGreetingSeederAndLeecher(t)
	p := lt.Piece(0)
	// Keep the first chunk from arriving, so that the piece stays partial.
	p.SetRequestWindow(2, 5)
	lt.DownloadPieces(0, 1)
	lt.AddClientPeer(seeder)
	waitFor(t, "the window to arrive", func() bool {
		return lt.chunkArrived(0, 1) && lt.chunkArrived(0, 2)
	})
	before := usefulChunks(lt)

	var arrivedInRelease bool
	// Refused for as long as the write of a chunk that arrived is still going on.
	waitFor(t, "the chunk to be forgotten", func() bool {
		return p.ForgetChunks(4, 5, func() { arrivedInRelease = lt.piece(0).chunkIndexDirty(2) })
	})
	qt.Check(t, qt.IsFalse(arrivedInRelease))

	waitFor(t, "the forgotten chunk to come back", func() bool { return lt.chunkArrived(0, 2) })
	qt.Check(t, qt.IsTrue(lt.chunkArrived(0, 1)))
	qt.Check(t, qt.IsFalse(lt.chunkArrived(0, 0)))
	qt.Check(t, qt.Equals(usefulChunks(lt)-before, int64(1)))
	qt.Check(t, qt.IsFalse(p.State().Complete))

	p.SetRequestWindow(0, math.MaxInt64)
	waitFor(t, "the piece to complete", func() bool { return p.State().Complete })
}

func TestForgetChunksRefused(t *testing.T) {
	seeder, lt := newGreetingSeederAndLeecher(t)
	lt.DownloadAll()
	lt.AddClientPeer(seeder)
	p := lt.Piece(0)
	waitFor(t, "the piece to complete", func() bool { return p.State().Complete })
	release := func() { t.Error("release called for a refused forget") }

	// No chunk in the range.
	qt.Check(t, qt.IsFalse(p.ForgetChunks(3, 3, release)))
	qt.Check(t, qt.IsFalse(p.ForgetChunks(5, 9, release)))

	// A piece waiting for its check.
	lt.cl.lock()
	lt.piecesQueuedForHash.Add(0)
	lt.cl.unlock()
	qt.Check(t, qt.IsFalse(p.ForgetChunks(0, 2, release)))
	lt.cl.lock()
	lt.piecesQueuedForHash.Remove(0)
	lt.cl.unlock()

	// A piece with a write that hasn't reached storage.
	lt.cl.lock()
	pw := lt.piece(0).incrementPendingWrites()
	lt.cl.unlock()
	qt.Check(t, qt.IsFalse(p.ForgetChunks(0, 2, release)))
	pw.decrementPendingWrites()

	qt.Check(t, qt.IsTrue(p.State().Complete))
	// Its check may still be finishing.
	waitFor(t, "the chunks to be forgotten", func() bool { return p.ForgetChunks(0, 2, nil) })
}
