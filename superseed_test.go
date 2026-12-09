package torrent

import (
	"io"
	"net"
	"testing"

	g "github.com/anacrolix/generics"
	"github.com/go-quicktest/qt"

	"github.com/anacrolix/torrent/internal/testutil"
	"github.com/anacrolix/torrent/storage"
)

func newSuperSeedTestConn(t *testing.T, tt *Torrent) *PeerConn {
	ours, theirs := net.Pipe()
	t.Cleanup(func() { theirs.Close() })
	go io.Copy(io.Discard, theirs)
	c := tt.cl.newConnection(ours, newConnectionOpts{network: "test"})
	c.setTorrent(tt)
	c.startMessageWriter()
	t.Cleanup(func() { c.closed.Set() })
	c.superSeeding = true
	tt.conns[c] = struct{}{}
	return c
}

func TestSuperSeedOffersOnePieceUntilRedistributed(t *testing.T) {
	cfg := TestingConfig(t)
	// Use in-memory piece completion: a completion database in the TempDir is still open when the
	// TempDir is removed, which fails on Windows. Close the storage after the Client.
	ci := storage.NewMMapWithCompletion(t.TempDir(), storage.NewMapPieceCompletion())
	t.Cleanup(func() { ci.Close() })
	cfg.DefaultStorage = ci
	cl, err := NewClient(cfg)
	qt.Assert(t, qt.IsNil(err))
	t.Cleanup(func() { cl.Close() })
	mi := testutil.GreetingMetaInfo()
	tt, _ := cl.AddTorrentInfoHash(mi.HashInfoBytes())
	cl.lock()
	defer cl.unlock()
	qt.Assert(t, qt.IsNil(tt.setInfoBytesLocked(mi.InfoBytes, nil)))
	tt.superSeeding = true
	for i := range tt.numPieces() {
		tt.setPieceCompletion(i, g.Some(true))
	}
	a := newSuperSeedTestConn(t, tt)
	b := newSuperSeedTestConn(t, tt)
	a.superSeedOfferNext()
	b.superSeedOfferNext()
	qt.Assert(t, qt.IsTrue(a.superSeedOffer.Ok))
	qt.Assert(t, qt.IsTrue(b.superSeedOffer.Ok))
	if tt.numPieces() > 1 {
		qt.Check(t, qt.Not(qt.Equals(a.superSeedOffer.Value, b.superSeedOffer.Value)))
	}
	first := a.superSeedOffer.Value
	// Nothing else has the piece yet, so the offer stays.
	tt.superSeedUpdate()
	qt.Check(t, qt.Equals(a.superSeedOffer.Value, first))
	// b reports having a's piece: a is given a new one.
	_, err = b.wireState.RecvHave(first, tt.numPiecesOption())
	qt.Assert(t, qt.IsNil(err))
	tt.superSeedUpdate()
	if tt.numPieces() > 2 {
		qt.Check(t, qt.IsTrue(a.superSeedOffer.Ok))
		qt.Check(t, qt.Not(qt.Equals(a.superSeedOffer.Value, first)))
	}
}
