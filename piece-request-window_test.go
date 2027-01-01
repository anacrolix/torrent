package torrent

import (
	"io"
	"math"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/go-quicktest/qt"

	requestStrategy "github.com/anacrolix/torrent/internal/request-strategy"
	"github.com/anacrolix/torrent/internal/testutil"
	"github.com/anacrolix/torrent/metainfo"
)

// A seeder of the greeting torrent and a leecher that has it added with 2 byte chunks, so its 5
// byte pieces have three chunks each. The leecher isn't connected to the seeder yet.
func newGreetingSeederAndLeecher(t *testing.T) (seeder *Client, leecherTorrent *Torrent) {
	greetingTempDir, mi := testutil.GreetingTestTorrent()
	t.Cleanup(func() { os.RemoveAll(greetingTempDir) })
	cfg := TestingConfig(t)
	cfg.Seed = true
	cfg.DataDir = greetingTempDir
	seeder, err := NewClient(cfg)
	qt.Assert(t, qt.IsNil(err))
	t.Cleanup(func() { seeder.Close() })
	seederTorrent, _, err := seeder.AddTorrentSpec(TorrentSpecFromMetaInfo(mi))
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.IsNil(seederTorrent.VerifyData()))

	cfg = TestingConfig(t)
	leecher, err := NewClient(cfg)
	qt.Assert(t, qt.IsNil(err))
	t.Cleanup(func() { leecher.Close() })
	spec := TorrentSpecFromMetaInfo(mi)
	spec.ChunkSize = 2
	leecherTorrent, _, err = leecher.AddTorrentSpec(spec)
	qt.Assert(t, qt.IsNil(err))
	return
}

func (t *Torrent) chunkArrived(piece pieceIndex, chunk chunkIndexType) bool {
	t.lockDomain()
	defer t.unlockDomain()
	return t.piece(piece).chunkIndexDirty(chunk)
}

func TestPieceRequestWindowChunks(t *testing.T) {
	_, lt := newGreetingSeederAndLeecher(t)
	window := func() (pieceRequestWindow, bool) {
		lt.lockDomain()
		defer lt.unlockDomain()
		w, ok := lt.pieceRequestWindows[0]
		return w, ok
	}
	p := lt.Piece(0)
	// Chunks are [0, 2), [2, 4) and [4, 5).
	for _, c := range []struct {
		begin, end int64
		want       pieceRequestWindow
	}{
		{2, 5, pieceRequestWindow{1, 3}},
		{1, 3, pieceRequestWindow{0, 2}},
		{3, 4, pieceRequestWindow{1, 2}},
		{4, 100, pieceRequestWindow{2, 3}},
		{3, 3, pieceRequestWindow{1, 1}},
		{4, 1, pieceRequestWindow{2, 2}},
		{5, 9, pieceRequestWindow{3, 3}},
		{-3, 1, pieceRequestWindow{0, 1}},
	} {
		p.SetRequestWindow(c.begin, c.end)
		got, ok := window()
		qt.Check(t, qt.IsTrue(ok), qt.Commentf("%v", c))
		qt.Check(t, qt.Equals(got, c.want), qt.Commentf("%v", c))
	}
	// The whole piece is no window at all.
	p.SetRequestWindow(0, 5)
	_, ok := window()
	qt.Check(t, qt.IsFalse(ok))
	p.SetRequestWindow(2, 5)
	p.SetRequestWindow(0, math.MaxInt64)
	_, ok = window()
	qt.Check(t, qt.IsFalse(ok))
}

// A responsive reader in the middle of a piece gets its bytes without the start of the piece
// being fetched, and the piece completes once the window is cleared.
func TestPieceRequestWindowSkipsChunksOutside(t *testing.T) {
	seeder, lt := newGreetingSeederAndLeecher(t)
	p := lt.Piece(0)
	p.SetRequestWindow(2, 5)
	// Keeps the piece wanted after the reader has left it, so that only the window holds back its
	// first chunk.
	lt.DownloadPieces(0, 1)

	r := lt.NewReader()
	defer r.Close()
	r.SetResponsive()
	r.SetReadahead(0)
	_, err := r.Seek(2, io.SeekStart)
	qt.Assert(t, qt.IsNil(err))
	lt.AddClientPeer(seeder)

	b := make([]byte, 3)
	_, err = io.ReadFull(r, b)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(string(b), "llo"))

	// The piece is still wanted, so given time the first chunk would have come if it were asked for.
	time.Sleep(100 * time.Millisecond)
	qt.Check(t, qt.IsFalse(lt.chunkArrived(0, 0)))
	qt.Check(t, qt.IsTrue(lt.chunkArrived(0, 1)))
	qt.Check(t, qt.IsTrue(lt.chunkArrived(0, 2)))
	qt.Check(t, qt.IsFalse(p.State().Complete))

	psc := lt.SubscribePieceStateChanges()
	defer psc.Close()
	p.SetRequestWindow(0, math.MaxInt64)
	for !p.State().Complete {
		select {
		case <-psc.Values:
		case <-time.After(10 * time.Second):
			t.Fatal("piece didn't complete after its window was cleared")
		}
	}
}

// A piece that was stopped before anything arrived leaves MaxUnverifiedBytes to the others.
func TestStoppedPieceLeavesUnverifiedBytes(t *testing.T) {
	tt, c := newPacingTestConn(t)
	tt.cl.config.MaxUnverifiedBytes = tt.info.PieceLength
	wantPieces(tt, PiecePriorityNormal, 1)
	candidates := func() []RequestIndex {
		return slices.Clone(c.getDesiredRequestState().Requests.requestIndexes)
	}
	qt.Check(t, qt.DeepEquals(candidates(), []RequestIndex{0}))
	tt.setPieceRequestWindow(0, 0, 0)
	qt.Check(t, qt.DeepEquals(candidates(), []RequestIndex{1}))
	// Web seeds don't take the window into account.
	var all []pieceIndex
	requestStrategy.GetRequestablePieces(
		tt.clientPieceRequestOrderKey().getRequestStrategyInput(tt.cl),
		tt.cl.pieceRequestOrder[tt.clientPieceRequestOrderKey()].pieces,
		func(_ metainfo.Hash, i int, _ requestStrategy.PieceRequestOrderState) bool {
			all = append(all, i)
			return true
		},
	)
	qt.Check(t, qt.DeepEquals(all, []pieceIndex{0}))
}
