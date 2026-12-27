package torrent

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"
	"unique"

	g "github.com/anacrolix/generics"
	"github.com/anacrolix/missinggo/v2"
	"github.com/go-quicktest/qt"

	"github.com/anacrolix/torrent/bencode"
	peerWire "github.com/anacrolix/torrent/internal/peer-wire"
	"github.com/anacrolix/torrent/internal/testutil"
	"github.com/anacrolix/torrent/metainfo"
	pp "github.com/anacrolix/torrent/peer_protocol"
	"github.com/anacrolix/torrent/storage"
)

func r(i, b, l pp.Integer) Request {
	return Request{i, ChunkSpec{b, l}}
}

// Check the given request is correct for various torrent offsets.
func TestTorrentRequest(t *testing.T) {
	const s = 472183431 // Length of torrent.
	for _, _case := range []struct {
		off int64   // An offset into the torrent.
		req Request // The expected request. The zero value means !ok.
	}{
		// Invalid offset.
		{-1, Request{}},
		{0, r(0, 0, 16384)},
		// One before the end of a piece.
		{1<<18 - 1, r(0, 1<<18-16384, 16384)},
		// Offset beyond torrent length.
		{472 * 1 << 20, Request{}},
		// One before the end of the torrent. Complicates the chunk length.
		{s - 1, r((s-1)/(1<<18), (s-1)%(1<<18)/(16384)*(16384), 12935)},
		{1, r(0, 0, 16384)},
		// One before end of chunk.
		{16383, r(0, 0, 16384)},
		// Second chunk.
		{16384, r(0, 16384, 16384)},
	} {
		req, ok := torrentOffsetRequest(472183431, 1<<18, 16384, _case.off)
		if (_case.req == Request{}) == ok {
			t.Fatalf("expected %v, got %v", _case.req, req)
		}
		if req != _case.req {
			t.Fatalf("expected %v, got %v", _case.req, req)
		}
	}
}

func TestAppendToCopySlice(t *testing.T) {
	orig := []int{1, 2, 3}
	dupe := append([]int{}, orig...)
	dupe[0] = 4
	if orig[0] != 1 {
		t.FailNow()
	}
}

func TestTorrentString(t *testing.T) {
	tor := &Torrent{}
	tor.infoHash.Ok = true
	tor.infoHash.Value[0] = 1
	s := tor.InfoHash().HexString()
	if s != "0100000000000000000000000000000000000000" {
		t.FailNow()
	}
}

// This benchmark is from the observation that a lot of overlapping Readers on
// a large torrent with small pieces had a lot of overhead in recalculating
// piece priorities everytime a reader (possibly in another Torrent) changed.
func BenchmarkUpdatePiecePriorities(b *testing.B) {
	const (
		numPieces   = 13410
		pieceLength = 256 << 10
	)
	cl := newTestingClient(b)
	t := cl.newTorrentForTesting()
	qt.Assert(b, qt.IsNil(t.setInfoUnlocked(&metainfo.Info{
		Pieces:      make([]byte, metainfo.HashSize*numPieces),
		PieceLength: pieceLength,
		Length:      pieceLength * numPieces,
	})))
	qt.Check(b, qt.Equals(t.numPieces(), 13410))
	for i := 0; i < 7; i += 1 {
		r := t.NewReader()
		r.SetReadahead(32 << 20)
		r.Seek(3500000, io.SeekStart)
	}
	qt.Check(b, qt.HasLen(t.readers, 7))
	for i := 0; i < t.numPieces(); i += 3 {
		t._completedPieces.Add(i)
	}
	t.DownloadPieces(0, t.numPieces())
	for b.Loop() {
		cl.lock()
		t.updateAllPiecePriorities("")
		cl.unlock()
	}
}

// Check that a torrent containing zero-length file(s) will start, and that
// they're created in the filesystem. The client storage is assumed to be
// file-based on the native filesystem based.
func testEmptyFilesAndZeroPieceLength(t *testing.T, cfg *ClientConfig) {
	cl, err := NewClient(cfg)
	qt.Assert(t, qt.IsNil(err))
	defer cl.Close()
	ib, err := bencode.Marshal(metainfo.Info{
		Name:        "empty",
		Length:      0,
		PieceLength: 0,
	})
	qt.Assert(t, qt.IsNil(err))
	fp := filepath.Join(cfg.DataDir, "empty")
	os.Remove(fp)
	qt.Check(t, qt.IsFalse(missinggo.FilePathExists(fp)))
	tt, err := cl.AddTorrent(&metainfo.MetaInfo{
		InfoBytes: ib,
	})
	qt.Assert(t, qt.IsNil(err))
	defer tt.Drop()
	tt.DownloadAll()
	qt.Assert(t, qt.IsTrue(cl.WaitAll()))
	qt.Check(t, qt.IsTrue(tt.Complete().Bool()))
	qt.Check(t, qt.IsTrue(missinggo.FilePathExists(fp)))
}

func TestEmptyFilesAndZeroPieceLengthWithFileStorage(t *testing.T) {
	cfg := TestingConfig(t)
	ci := storage.NewFile(cfg.DataDir)
	defer ci.Close()
	cfg.DefaultStorage = ci
	testEmptyFilesAndZeroPieceLength(t, cfg)
}

func TestPieceHashFailed(t *testing.T) {
	mi := testutil.GreetingMetaInfo()
	cl := newTestingClient(t)
	tt := cl.newTorrent(mi.HashInfoBytes(), badStorage{})
	tt.setChunkSize(2)
	tt.cl.lock()
	qt.Assert(t, qt.IsNil(tt.setInfoBytesLocked(mi.InfoBytes, nil)))
	tt.cl.unlock()
	tt.lockDomain()
	tt.dirtyChunks.AddRange(
		uint64(tt.pieceRequestIndexBegin(1)),
		uint64(tt.pieceRequestIndexBegin(1)+3))
	qt.Assert(t, qt.IsTrue(tt.pieceAllDirty(1)))
	tt.pieceHashed(1, false, nil)
	// Dirty chunks should be cleared so we can try again.
	qt.Assert(t, qt.IsFalse(tt.pieceAllDirty(1)))
	tt.unlockDomain()
}

// Check the behaviour of Torrent.Metainfo when metadata is not completed.
func TestTorrentMetainfoIncompleteMetadata(t *testing.T) {
	cfg := TestingConfig(t)
	cfg.Debug = true
	// Disable this just because we manually initiate a connection without it.
	cfg.MinPeerExtensions.SetBit(pp.ExtensionBitFast, false)
	cl, err := NewClient(cfg)
	qt.Assert(t, qt.IsNil(err))
	defer cl.Close()

	mi := testutil.GreetingMetaInfo()
	ih := mi.HashInfoBytes()

	tt, _ := cl.AddTorrentInfoHash(ih)
	qt.Check(t, qt.IsNil(tt.Metainfo().InfoBytes))
	qt.Check(t, qt.IsFalse(tt.haveAllMetadataPieces()))

	nc, err := net.Dial("tcp", fmt.Sprintf(":%d", cl.LocalPort()))
	qt.Assert(t, qt.IsNil(err))
	defer nc.Close()

	var pex PeerExtensionBits
	pex.SetBit(pp.ExtensionBitLtep, true)
	hr, err := pp.Handshake(context.Background(), nc, &ih, [20]byte{}, pex)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.IsTrue(hr.PeerExtensionBits.GetBit(pp.ExtensionBitLtep)))
	qt.Check(t, qt.Equals(hr.PeerID, cl.PeerID()))
	qt.Check(t, qt.Equals(hr.Hash, ih))

	qt.Check(t, qt.Equals(tt.metadataSize(), 0))

	func() {
		cl.lock()
		defer cl.unlock()
		go func() {
			_, err = nc.Write(pp.Message{
				Type:       pp.Extended,
				ExtendedID: pp.HandshakeExtendedID,
				ExtendedPayload: func() []byte {
					d := map[string]interface{}{
						"metadata_size": len(mi.InfoBytes),
					}
					b, err := bencode.Marshal(d)
					if err != nil {
						panic(err)
					}
					return b
				}(),
			}.MustMarshalBinary())
			qt.Assert(t, qt.IsNil(err))
		}()
		tt.metadataChanged.Wait()
	}()
	qt.Check(t, qt.DeepEquals(tt.metadataBytes, make([]byte, len(mi.InfoBytes))))
	qt.Check(t, qt.IsFalse(tt.haveAllMetadataPieces()))
	qt.Check(t, qt.IsNil(tt.Metainfo().InfoBytes))
}

func TestRelativeAvailabilityHaveNone(t *testing.T) {
	var err error
	cl := newTestingClient(t)
	mi, _ := testutil.Greeting.Generate(5)
	tt := cl.newTorrentOpt(AddTorrentOpts{InfoHash: mi.HashInfoBytes()})
	tt.setChunkSize(2)
	g.MakeMapIfNil(&tt.conns)
	pc := PeerConn{wireState: new(peerWire.NewState())}
	pc.t = tt
	g.InitNew(&pc.callbacks)
	tt.cl.lock()
	tt.conns[&pc] = struct{}{}
	err = pc.peerSentHave(0)
	tt.cl.unlock()
	qt.Assert(t, qt.IsNil(err))
	err = tt.SetInfoBytes(mi.InfoBytes)
	qt.Assert(t, qt.IsNil(err))
	tt.cl.lock()
	err = pc.peerSentHaveNone()
	tt.cl.unlock()
	qt.Assert(t, qt.IsNil(err))
	tt.Drop()
	tt.assertAllPiecesRelativeAvailabilityZero()
}

// A peer can go from having all pieces, to none, to some. Its availability must still be fully
// removed when the conn goes away.
func TestRelativeAvailabilityHaveAllHaveNoneHave(t *testing.T) {
	cl := newTestingClient(t)
	mi, _ := testutil.Greeting.Generate(5)
	tt := cl.newTorrentOpt(AddTorrentOpts{InfoHash: mi.HashInfoBytes()})
	tt.setChunkSize(2)
	g.MakeMapIfNil(&tt.conns)
	qt.Assert(t, qt.IsNil(tt.SetInfoBytes(mi.InfoBytes)))
	pc := PeerConn{wireState: new(peerWire.NewState())}
	pc.t = tt
	g.InitNew(&pc.callbacks)
	tt.cl.lock()
	tt.conns[&pc] = struct{}{}
	qt.Assert(t, qt.IsNil(pc.onPeerSentHaveAll()))
	qt.Assert(t, qt.IsNil(pc.peerSentHaveNone()))
	qt.Check(t, qt.HasLen(tt.connsWithAllPieces, 0))
	qt.Assert(t, qt.IsNil(pc.peerSentHave(0)))
	qt.Check(t, qt.Equals(tt.piece(0).availability(), 1))
	qt.Check(t, qt.Equals(tt.piece(1).availability(), 0))
	tt.cl.unlock()
	// Dropping asserts all relative availability returns to zero.
	tt.Drop()
}

func TestAppendMissingStringsSkipsRepeats(t *testing.T) {
	qt.Check(t, qt.DeepEquals(
		appendMissingStrings(
			[]string{"http://existing"},
			[]string{"http://a", "http://b", "http://a", "http://existing"}),
		[]string{"http://existing", "http://a", "http://b"}))
}

// A torrent with many leading empty files before a data file: a valid shape (empty files are
// common as padding/placeholders) that made makePieces rescan the empty files for every piece.
func benchmarkMakePiecesInfo(n int) *metainfo.Info {
	const pieceLength = 1 << 14
	files := make([]metainfo.FileInfo, 0, n+1)
	for i := 0; i < n; i++ {
		files = append(files, metainfo.FileInfo{Length: 0, Path: []string{"pad", fmt.Sprintf("%d", i)}})
	}
	files = append(files, metainfo.FileInfo{Length: int64(n) * pieceLength, Path: []string{"data"}})
	return &metainfo.Info{
		Name:        "x",
		PieceLength: pieceLength,
		Pieces:      make([]byte, 20*n),
		Files:       files,
	}
}

func BenchmarkMakePieces(b *testing.B) {
	cl, err := NewClient(TestingConfig(b))
	qt.Assert(b, qt.IsNil(err))
	defer cl.Close()
	info := benchmarkMakePiecesInfo(20000)
	tt := cl.newTorrentForTesting()
	cl.lock()
	defer cl.unlock()
	tt.info = info
	tt.fileSegmentsIndex.Set(info.FileSegmentsIndex())
	tt.initFiles()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tt.makePieces()
	}
}

type blockingMarkCompleteStorage struct {
	storage.ClientImpl
	piece   int
	marking chan struct{}
	release chan struct{}
}

func (me *blockingMarkCompleteStorage) OpenTorrent(
	ctx context.Context, info *metainfo.Info, ih metainfo.Hash,
) (ti storage.TorrentImpl, err error) {
	ti, err = me.ClientImpl.OpenTorrent(ctx, info, ih)
	if err != nil {
		return
	}
	piece := ti.Piece
	ti.Piece = func(p metainfo.Piece) storage.PieceImpl {
		return blockingMarkCompletePiece{piece(p), p.Index() == me.piece, me}
	}
	return
}

type blockingMarkCompletePiece struct {
	storage.PieceImpl
	block bool
	s     *blockingMarkCompleteStorage
}

func (me blockingMarkCompletePiece) MarkComplete() error {
	if me.block {
		close(me.s.marking)
		<-me.s.release
	}
	return me.PieceImpl.MarkComplete()
}

func TestVerifyDataWaitsForCompletionToBeRecorded(t *testing.T) {
	dir := t.TempDir()
	testutil.CreateDummyTorrentData(dir)
	mi := testutil.GreetingMetaInfo()
	info, err := mi.UnmarshalInfo()
	qt.Assert(t, qt.IsNil(err))
	st := &blockingMarkCompleteStorage{
		ClientImpl: storage.NewFileOpts(storage.NewFileClientOpts{
			ClientBaseDir:   dir,
			PieceCompletion: storage.NewMapPieceCompletion(),
			UsePartFiles:    g.Some(false),
		}),
		piece:   info.NumPieces() - 1,
		marking: make(chan struct{}),
		release: make(chan struct{}),
	}
	cl, err := NewClient(TestingConfig(t))
	qt.Assert(t, qt.IsNil(err))
	defer cl.Close()
	tt, _ := cl.AddTorrentOpt(AddTorrentOpts{
		InfoHash:                 mi.HashInfoBytes(),
		InfoBytes:                mi.InfoBytes,
		Storage:                  st,
		DisableInitialPieceCheck: true,
	})
	verified := make(chan error, 1)
	go func() { verified <- tt.VerifyData() }()
	<-st.marking
	select {
	case err := <-verified:
		qt.Check(t, qt.IsNil(err))
		t.Fatalf("VerifyData returned while the last piece was being marked complete, with %v of %v bytes complete",
			tt.BytesCompleted(), tt.Length())
	case <-time.After(100 * time.Millisecond):
	}
	close(st.release)
	qt.Assert(t, qt.IsNil(<-verified))
	qt.Check(t, qt.Equals(tt.BytesCompleted(), tt.Length()))
	qt.Check(t, qt.IsTrue(tt.Complete().Bool()))
}

func TestIssue1268UpdateCompletionInvariant(t *testing.T) {
	const pieceLength = 16384
	info := metainfo.Info{
		Name:        "issue1268",
		Length:      pieceLength,
		PieceLength: pieceLength,
		Pieces:      make([]byte, 20),
	}
	infoBytes, err := bencode.Marshal(info)
	qt.Assert(t, qt.IsNil(err))
	mi := &metainfo.MetaInfo{InfoBytes: infoBytes}
	ih := mi.HashInfoBytes()

	l, err := net.Listen("tcp4", "127.0.0.1:0")
	qt.Assert(t, qt.IsNil(err))
	t.Cleanup(func() { _ = l.Close() })

	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		_, err = pp.Handshake(context.Background(), conn, &ih, [20]byte{1}, pp.NewPeerExtensionBytes(pp.ExtensionBitFast))
		if err != nil {
			_ = conn.Close()
			return
		}
		_, _ = conn.Write(pp.Message{Type: pp.HaveAll}.MustMarshalBinary())
		go func() { _, _ = io.Copy(io.Discard, conn) }()
		accepted <- conn
	}()

	storageDir := t.TempDir()
	pc := storage.NewMapPieceCompletion()
	st := storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir:   storageDir,
		PieceCompletion: pc,
		UsePartFiles:    g.Some(false),
	})
	defer st.Close()

	var tt *Torrent
	disconnected := make(chan struct{}, 1)
	cfg := TestingConfig(t)
	cfg.DisableUTP = true
	cfg.DisableIPv6 = true
	cfg.KeepAliveTimeout = time.Minute
	cfg.HeaderObfuscationPolicy = HeaderObfuscationPolicy{Preferred: false, RequirePreferred: true}
	cfg.DropMutuallyCompletePeers = true
	cfg.DefaultStorage = st
	cfg.Callbacks.StatusUpdated = append(cfg.Callbacks.StatusUpdated, func(e StatusUpdatedEvent) {
		if e.Event == PeerDisconnected && tt != nil {
			tt.assertPendingPiecesMatchRequestOrder()
			select {
			case disconnected <- struct{}{}:
			default:
			}
		}
	})

	cl, err := NewClient(cfg)
	qt.Assert(t, qt.IsNil(err))
	defer cl.Close()

	tt, err = cl.AddTorrent(mi)
	qt.Assert(t, qt.IsNil(err))
	<-tt.GotInfo()
	tt.Piece(0).SetPriority(PiecePriorityNormal)
	tt.AddPeers([]PeerInfo{{Addr: l.Addr(), Trusted: true}})

	var peerConn net.Conn
	select {
	case peerConn = <-accepted:
		t.Cleanup(func() { _ = peerConn.Close() })
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for peer handshake")
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		var hasAll bool
		tt.callDomainTurn(func() {
			for c := range tt.conns {
				all, known := c.peerHasAllPieces()
				if all && known {
					hasAll = true
					break
				}
			}
		})
		if hasAll {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for peer HaveAll")
		}
		time.Sleep(5 * time.Millisecond)
	}

	qt.Assert(t, qt.IsNil(os.WriteFile(filepath.Join(storageDir, "issue1268"), make([]byte, pieceLength), 0o600)))
	qt.Assert(t, qt.IsNil(pc.Set(metainfo.PieceKey{InfoHash: ih, Index: 0}, g.Some(true))))
	tt.Piece(0).UpdateCompletion()

	select {
	case <-disconnected:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for mutually complete peer disconnect")
	}
}

func TestKnownSwarmRace(t *testing.T) {
	cl, err := NewClient(TestingConfig(t))
	qt.Assert(t, qt.IsNil(err))
	defer cl.Close()
	tt, _ := cl.AddTorrentInfoHash([20]byte{1})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 2000 {
			addr := netip.AddrPortFrom(netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)}), 6881)
			tt.AddPeers([]PeerInfo{{Addr: addr}})
		}
	}()
	for {
		select {
		case <-done:
			return
		default:
			tt.KnownSwarm()
		}
	}
}

// The piece request order key carries the torrent's current infohash, also after it changes, as it
// does when a torrent added by its v2 short hash gets its v1 hash.
func TestPieceRequestOrderKeyInfohash(t *testing.T) {
	cl := newTestingClient(t)
	cl.lock()
	defer cl.unlock()
	tor := cl.newTorrentForTesting()
	qt.Check(t, qt.Equals(tor.pieceRequestOrderKey(0).InfoHash, unique.Make(testingTorrentInfoHash)))
	newHash := metainfo.Hash{2}
	tor.infoHash.Set(newHash)
	qt.Check(t, qt.Equals(tor.pieceRequestOrderKey(1).InfoHash, unique.Make(newHash)))
}
