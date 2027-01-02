package torrent

import (
	"net"
	"net/netip"
	"runtime"
	"testing"

	"github.com/anacrolix/torrent/metainfo"
	pp "github.com/anacrolix/torrent/peer_protocol"
	"github.com/anacrolix/torrent/smartban"
)

// heapAlloc is the heap in use after two collections.
func heapAlloc() uint64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// When every block recorded is forgotten, the smart ban cache gives back
// the memory of its map: a backlog of blocks waiting for their piece's hash
// does not keep it once it is gone.
func TestSmartBanForgetAllGivesTheMapBack(t *testing.T) {
	const blocks = 200_000
	var cache smartban.Cache[netip.Addr, RequestIndex, uint64]
	cache.Hash = func(b []byte) uint64 { return uint64(len(b)) }
	cache.Init()
	before := heapAlloc()
	var data [16]byte
	for i := range blocks {
		cache.RecordBlock(netip.Addr{}, RequestIndex(i), data[:])
	}
	full := heapAlloc()
	cache.ForgetBlockSeq(func(yield func(RequestIndex) bool) {
		for i := range blocks {
			if !yield(RequestIndex(i)) {
				return
			}
		}
	})
	after := heapAlloc()
	runtime.KeepAlive(&cache)
	if cache.HasBlocks() {
		t.Fatal("blocks left after forgetting all")
	}
	t.Logf("heap: %d KiB before, %d KiB with %d blocks, %d KiB after forgetting them", before>>10, full>>10, blocks, after>>10)
	if after > before+(full-before)/10 {
		t.Errorf("the map keeps %d KiB after forgetting every block (%d KiB at the peak)", (after-before)>>10, (full-before)>>10)
	}
}

// A block received again for a piece already complete is not recorded by
// the smart ban: no hash of the piece comes again to forget it. One for a
// piece whose blocks are all in, waiting for its hash, is: the hash forgets
// it. Nor is one of a piece being marked after its hash: the hash forgot its
// blocks already.
func TestSmartBanSkipsRedundantBlockOfCompletePiece(t *testing.T) {
	var cl Client
	cfg := TestingConfig(t)
	ts := &torrentStorage{}
	cfg.DefaultStorage = &torrentStorageClient{ts: ts}
	cl.init(cfg)
	tor, _ := cl.AddTorrentOpt(AddTorrentOpts{
		InfoHash:                 testingTorrentInfoHash,
		Storage:                  &torrentStorageClient{ts: ts},
		DisableInitialPieceCheck: true,
	})
	const chunk = defaultChunkSize
	if err := tor.setInfoUnlocked(&metainfo.Info{Pieces: make([]byte, 60), Length: 3 * chunk, PieceLength: chunk}); err != nil {
		t.Fatal(err)
	}
	r, _ := net.Pipe()
	cn := cl.newConnection(r, newConnectionOpts{
		outgoing:   true,
		remoteAddr: netip.AddrPortFrom(netip.AddrFrom4([4]byte{1, 2, 3, 4}), 1234),
		network:    r.RemoteAddr().Network(),
		connString: regularNetConnPeerConnConnString(r),
	})
	if !cn.bannableAddr.Ok {
		t.Fatal("the connection has no bannable address")
	}
	cn.setTorrent(tor)

	tor.lockDomain()
	defer tor.unlockDomain()
	tor._completedPieces.Add(0)      // piece 0: complete
	tor.piece(1).unpendChunkIndex(0) // piece 1: its block in, waiting for its hash
	tor.piece(2).unpendChunkIndex(0) // piece 2: hashed right, being marked
	tor.pieces[2].check = pieceCheckMarking
	for _, piece := range []pp.Integer{0, 1, 2} {
		cn.wireState.ExpectChunk(tor.requestIndexToRequest(tor.pieceRequestIndexBegin(int(piece))))
		if err := cn.receiveChunk(&pp.Message{Type: pp.Piece, Index: piece, Piece: make([]byte, chunk)}); err != nil {
			t.Fatalf("piece %d: %v", piece, err)
		}
	}
	if tor.hasSmartbanDataForPiece(0) {
		t.Error("a block of a piece already complete is kept by the smart ban: nothing forgets it")
	}
	if tor.hasSmartbanDataForPiece(2) {
		t.Error("a block of a piece being marked is kept by the smart ban: its hash forgot the blocks already")
	}
	if !tor.hasSmartbanDataForPiece(1) {
		t.Error("a block of a piece waiting for its hash is not recorded")
	}
}
