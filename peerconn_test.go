package torrent

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"expvar"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"weak"

	g "github.com/anacrolix/generics"
	"github.com/go-quicktest/qt"
	"golang.org/x/time/rate"

	"github.com/anacrolix/torrent/bencode"
	peerWire "github.com/anacrolix/torrent/internal/peer-wire"
	"github.com/anacrolix/torrent/merkle"
	"github.com/anacrolix/torrent/metainfo"
	pp "github.com/anacrolix/torrent/peer_protocol"
	"github.com/anacrolix/torrent/storage"
	infohash_v2 "github.com/anacrolix/torrent/types/infohash-v2"
)

// Ensure that no race exists between sending a bitfield, and a subsequent
// Have that would potentially alter it.
func TestSendBitfieldThenHave(t *testing.T) {
	cl := newTestingClient(t)
	c := cl.newConnection(nil, newConnectionOpts{network: "io.Pipe"})
	c.setTorrent(cl.newTorrentForTesting())
	// I think code to handle zero size, no-name torrents is missing. It should be fine to a point.
	err := c.t.setInfoUnlocked(&metainfo.Info{
		Pieces:      make([]byte, metainfo.HashSize*3),
		Name:        "dummy",
		PieceLength: 1,
		Length:      3,
	})
	qt.Assert(t, qt.IsNil(err))
	r, w := io.Pipe()
	// c.r = r
	c.w = w
	c.startMessageWriter()
	c.locker().Lock()
	c.t._completedPieces.Add(1)
	c.postBitfield( /*[]bool{false, true, false}*/ )
	c.locker().Unlock()
	c.locker().Lock()
	c.have(2)
	c.locker().Unlock()
	b := make([]byte, 15)
	n, err := io.ReadFull(r, b)
	c.locker().Lock()
	// This will cause connection.writer to terminate.
	c.closed.Set()
	c.locker().Unlock()
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.Equals(n, 15))
	// Here we see that the bitfield doesn't have piece 2 set, as that should
	// arrive in the following Have message.
	qt.Assert(t, qt.Equals(string(b), "\x00\x00\x00\x02\x05@\x00\x00\x00\x05\x04\x00\x00\x00\x02"))
}

type torrentStorage struct {
	allChunksWritten sync.WaitGroup
	// If set, chunks are also written here, to include the cost of a real write.
	file *os.File
}

func (me *torrentStorage) Close() error { return nil }

func (me *torrentStorage) Piece(mp metainfo.Piece) storage.PieceImpl {
	return me
}

func (me *torrentStorage) Completion() storage.Completion {
	return storage.Completion{}
}

func (me *torrentStorage) MarkComplete() error {
	return nil
}

func (me *torrentStorage) MarkNotComplete() error {
	return nil
}

func (me *torrentStorage) ReadAt([]byte, int64) (int, error) {
	return 0, errors.New("not implemented")
}

func (me *torrentStorage) WriteAt(b []byte, off int64) (int, error) {
	if len(b) != defaultChunkSize {
		panic(len(b))
	}
	if me.file != nil {
		if _, err := me.file.WriteAt(b, off); err != nil {
			panic(err)
		}
	}
	me.allChunksWritten.Done()
	return len(b), nil
}

type torrentStorageClient struct {
	ts       *torrentStorage
	capacity storage.TorrentCapacity
}

func (t torrentStorageClient) OpenTorrent(ctx context.Context, info *metainfo.Info, infoHash metainfo.Hash) (storage.TorrentImpl, error) {
	ts := t.ts
	return storage.TorrentImpl{Piece: ts.Piece, Close: ts.Close, Capacity: t.capacity}, nil
}

func BenchmarkConnectionMainReadLoop(b *testing.B) {
	var cl Client
	cfg := TestingConfig(b)
	ts := &torrentStorage{}
	cfg.DefaultStorage = &torrentStorageClient{ts: ts}
	cl.init(cfg)
	t, _ := cl.AddTorrentOpt(AddTorrentOpts{
		InfoHash:                 testingTorrentInfoHash,
		Storage:                  &torrentStorageClient{ts: ts},
		DisableInitialPieceCheck: true,
	})
	qt.Assert(b, qt.IsNil(t.setInfoUnlocked(&metainfo.Info{
		Pieces:      make([]byte, 20),
		Length:      1 << 20,
		PieceLength: 1 << 20,
	})))
	//t.storage = &storage.Torrent{TorrentImpl: storage.TorrentImpl{Piece: ts.Piece, Close: ts.Close}}
	//t.onSetInfo()
	cl.lock()
	t.updatePiecePriority(0, "benchmark setup")
	cl.unlock()
	r, w := net.Pipe()
	b.Logf("pipe reader remote addr: %v", r.RemoteAddr())
	cn := cl.newConnection(r, newConnectionOpts{
		outgoing: true,
		// TODO: This is a hack to give the pipe a bannable remote address.
		remoteAddr: netip.AddrPortFrom(netip.AddrFrom4([4]byte{1, 2, 3, 4}), 1234),
		network:    r.RemoteAddr().Network(),
		connString: regularNetConnPeerConnConnString(r),
	})
	qt.Assert(b, qt.IsTrue(cn.bannableAddr.Ok))
	cn.setTorrent(t)
	requestIndexBegin := t.pieceRequestIndexBegin(0)
	requestIndexEnd := t.pieceRequestIndexBegin(1)
	eachRequestIndex := func(f func(ri RequestIndex)) {
		for ri := requestIndexBegin; ri < requestIndexEnd; ri++ {
			f(ri)
		}
	}
	const chunkSize = defaultChunkSize
	numRequests := requestIndexEnd - requestIndexBegin
	msgBufs := make([][]byte, 0, numRequests)
	eachRequestIndex(func(ri RequestIndex) {
		msgBufs = append(msgBufs, pp.Message{
			Type:  pp.Piece,
			Piece: make([]byte, chunkSize),
			Begin: pp.Integer(chunkSize) * pp.Integer(ri),
		}.MustMarshalBinary())
	})
	// errgroup can't handle this pattern...
	allErrors := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		t.lockDomain()
		err := cn.mainReadLoop()
		t.unlockDomain()
		if errors.Is(err, io.EOF) {
			err = nil
		}
		allErrors <- err
	}()
	b.SetBytes(chunkSize * int64(numRequests))
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < b.N; i += 1 {
			cl.lock()
			// The chunk must be written to storage everytime, to ensure the
			// writeSem is unlocked.
			t.pendAllChunkSpecs(0)
			eachRequestIndex(func(ri RequestIndex) {
				cn.wireState.ExpectChunk(cn.t.requestIndexToRequest(ri))
			})
			cl.unlock()
			ts.allChunksWritten.Add(int(numRequests))
			for _, wb := range msgBufs {
				n, err := w.Write(wb)
				qt.Assert(b, qt.IsNil(err))
				qt.Assert(b, qt.Equals(n, len(wb)))
			}
			// This is unlocked by a successful write to storage. So this unblocks when that is
			// done.
			ts.allChunksWritten.Wait()
		}
		if err := w.Close(); err != nil {
			panic(err)
		}
	}()
	go func() {
		wg.Wait()
		close(allErrors)
	}()
	var err error
	for err = range allErrors {
		if err != nil {
			break
		}
	}
	qt.Assert(b, qt.IsNil(err))
	qt.Assert(b, qt.Equals(cn._stats.ChunksReadUseful.Int64(), int64(b.N)*int64(numRequests)))
	qt.Assert(b, qt.IsTrue(t.smartBanCache.HasBlocks()))
}

func TestPeerConnRejectsUnsolicitedHashes(t *testing.T) {
	var knownRoot infohash_v2.T
	knownRoot[0] = 1
	cl := &Client{}
	cl._mu.client = cl
	cl.unlockHandlers.init()
	cl._mu.unlockHandlers = &cl.unlockHandlers
	cl.slogger = slog.Default()
	tor := &Torrent{
		cl:        cl,
		domain:    cl.newLockDomain(),
		chunkSize: defaultChunkSize,
		files: &[]*File{{
			piecesRoot: g.Some(knownRoot),
		}},
	}
	var msgBuf bytes.Buffer
	// Feed the message through the read loop so this covers the network-reachable path, not just the
	// private handler.
	msg := pp.Message{
		Type:   pp.Hashes,
		Length: 1,
		Hashes: [][32]byte{{}},
	}
	qt.Assert(t, qt.IsNil(msg.WriteTo(&msgBuf)))
	cn := &PeerConn{
		wireState: new(peerWire.NewState()),
		cl:        cl,
		t:         tor,
		callbacks: &Callbacks{},
		r:         bytes.NewReader(msgBuf.Bytes()),
	}

	cn.t.lockDomain()
	err := cn.mainReadLoop()
	cn.t.unlockDomain()
	qt.Assert(t, qt.IsNotNil(err))
	qt.Assert(t, qt.StringContains(err.Error(), "unsolicited hashes message"))
}

func TestPeerConnAcceptsSolicitedHashes(t *testing.T) {
	pieceHashes := [][32]byte{{}, {}}
	piecesRoot := infohash_v2.T(merkle.Root(pieceHashes))
	cl := &Client{}
	tor := &Torrent{
		cl:        cl,
		chunkSize: defaultChunkSize,
		info: &metainfo.Info{
			PieceLength: 1,
			// Two zero v1 piece hashes; the per-piece hash is derived from here now.
			Pieces: make([]byte, 2*metainfo.HashSize),
		},
		pieces: make([]pieceState, 2),
		files: &[]*File{{
			t:          nil,
			length:     2,
			fi:         metainfo.FileInfo{Length: 2, PiecesRoot: g.Some(piecesRoot)},
			piecesRoot: g.Some(piecesRoot),
		}},
	}
	(*tor.files)[0].t = tor
	msg := pp.Message{
		Type:       pp.Hashes,
		PiecesRoot: piecesRoot,
		Length:     2,
		Hashes:     pieceHashes,
	}
	cn := &PeerConn{
		wireState: new(peerWire.NewState()),
		cl:        cl,
		t:         tor,
	}
	cn.wireState.SentHashRequest(peerWire.HashRequestFromMessage(&msg))

	qt.Assert(t, qt.IsNil(cn.onReadHashes(&msg)))
	qt.Assert(t, qt.IsTrue(slices.Collect(cn.wireState.OutstandingHashRequests()) == nil))
	// An answered request isn't made again.
	qt.Assert(t, qt.IsFalse(cn.wireState.SentHashRequest(peerWire.HashRequestFromMessage(&msg))))
	// Matching the requested root should promote the received file layer hashes into piece v2 hashes.
	qt.Assert(t, qt.DeepEquals(tor.pieces[0].hashV2, &pieceHashes[0]))
	qt.Assert(t, qt.DeepEquals(tor.pieces[1].hashV2, &pieceHashes[1]))
}

func TestPeerConnRejectsHashesForMissingRoot(t *testing.T) {
	var knownRoot infohash_v2.T
	knownRoot[0] = 1
	var missingRoot infohash_v2.T
	missingRoot[0] = 2
	cl := &Client{}
	tor := &Torrent{
		cl:        cl,
		chunkSize: defaultChunkSize,
		files: &[]*File{{
			piecesRoot: g.Some(knownRoot),
		}},
	}
	msg := pp.Message{
		Type:       pp.Hashes,
		PiecesRoot: missingRoot,
		Length:     1,
		Hashes:     [][32]byte{{}},
	}
	cn := &PeerConn{
		wireState: new(peerWire.NewState()),
		cl:        cl,
		t:         tor,
	}
	cn.wireState.SentHashRequest(peerWire.HashRequestFromMessage(&msg))

	err := cn.onReadHashes(&msg)
	qt.Assert(t, qt.IsNotNil(err))
	qt.Assert(t, qt.StringContains(err.Error(), "no file for pieces root"))
}

func TestRequestMissingHashesTrailingSingleHash(t *testing.T) {
	// A v2 file with fileNumPieces % 512 == 1 leaves a single hash in the last
	// request block. That used to round up to a request length of 1 and hit
	// panic(length) in requestMissingHashes.
	const numPieces = 513
	const pieceLength = int64(1) << 14
	var piecesRoot [32]byte
	piecesRoot[0] = 1
	cl := &Client{}
	tor := &Torrent{
		cl:        cl,
		chunkSize: defaultChunkSize,
		info: &metainfo.Info{
			MetaVersion: 2,
			Name:        "dummy",
			PieceLength: pieceLength,
			FileTree: metainfo.FileTree{
				Dir: map[string]metainfo.FileTree{
					"dummy": {File: metainfo.FileTreeFile{
						Length:     pieceLength * numPieces,
						PiecesRoot: string(piecesRoot[:]),
					}},
				},
			},
		},
		pieces: make([]pieceState, numPieces),
	}
	tor.initFiles()
	c := &PeerConn{
		wireState: new(peerWire.NewState()),
		cl:        cl,
		t:         tor,
	}
	c.v2 = true
	c.wireState.RecvHaveAll()
	c.initMessageWriter()
	c.requestMissingHashes()
	// The trailing block must be requested with the BEP 52 minimum length of 2.
	trailing := false
	for hr := range c.wireState.OutstandingHashRequests() {
		if hr.Index == 512 {
			qt.Assert(t, qt.Equals(hr.Length, pp.Integer(2)))
			trailing = true
		}
	}
	qt.Assert(t, qt.IsTrue(trailing))
}

// A single-piece file takes no hash request, but its piece still counts towards where later files
// begin. Otherwise a later file's pieces are looked up shifted onto the single piece, whose v2 hash
// is never set, and that file's hashes are requested again after every reply.
func TestRequestMissingHashesAfterSinglePieceFile(t *testing.T) {
	const pieceLength = int64(1) << 14
	cl := &Client{}
	tor := &Torrent{
		cl:        cl,
		chunkSize: defaultChunkSize,
		info: &metainfo.Info{
			MetaVersion: 2,
			Name:        "dummy",
			PieceLength: pieceLength,
			FileTree: metainfo.FileTree{
				Dir: map[string]metainfo.FileTree{
					"a": {File: metainfo.FileTreeFile{
						Length:     pieceLength,
						PiecesRoot: string(make([]byte, 31)) + "\x01",
					}},
					"b": {File: metainfo.FileTreeFile{
						Length:     4 * pieceLength,
						PiecesRoot: string(make([]byte, 31)) + "\x02",
					}},
				},
			},
		},
		pieces: make([]pieceState, 5),
	}
	tor.initFiles()
	c := &PeerConn{
		wireState: new(peerWire.NewState()),
		cl:        cl,
		t:         tor,
	}
	c.v2 = true
	c.wireState.RecvHaveAll()
	c.initMessageWriter()
	c.requestMissingHashes()
	sent := slices.Collect(c.wireState.OutstandingHashRequests())
	qt.Assert(t, qt.HasLen(sent, 1))
	// The reply arrives: the request is done, and b's piece hashes are set.
	qt.Assert(t, qt.IsNil(c.wireState.RecvHashReject(sent[0])))
	for i := 1; i < 5; i++ {
		tor.pieces[i].hashV2 = &[32]byte{byte(i)}
	}
	c.requestMissingHashes()
	qt.Check(t, qt.HasLen(slices.Collect(c.wireState.OutstandingHashRequests()), 0))
}

func TestConnPexPeerFlags(t *testing.T) {
	var (
		tcpAddr = &net.TCPAddr{IP: net.IPv6loopback, Port: 4848}
		udpAddr = &net.UDPAddr{IP: net.IPv6loopback, Port: 4848}
	)
	testcases := []struct {
		conn *PeerConn
		f    pp.PexPeerFlags
	}{
		{&PeerConn{outgoing: false, peerExtendedHandshake: peerExtendedHandshake{PeerPrefersEncryption: false}}, 0},
		{&PeerConn{outgoing: false, peerExtendedHandshake: peerExtendedHandshake{PeerPrefersEncryption: true}}, pp.PexPrefersEncryption},
		{&PeerConn{outgoing: true, peerExtendedHandshake: peerExtendedHandshake{PeerPrefersEncryption: false}}, pp.PexOutgoingConn},
		{&PeerConn{outgoing: true, peerExtendedHandshake: peerExtendedHandshake{PeerPrefersEncryption: true}}, pp.PexOutgoingConn | pp.PexPrefersEncryption},
		{&PeerConn{RemoteAddr: udpAddr, Network: udpAddr.Network()}, pp.PexSupportsUtp},
		{&PeerConn{RemoteAddr: udpAddr, Network: udpAddr.Network(), outgoing: true}, pp.PexOutgoingConn | pp.PexSupportsUtp},
		{&PeerConn{RemoteAddr: tcpAddr, Network: tcpAddr.Network(), outgoing: true}, pp.PexOutgoingConn},
		{&PeerConn{RemoteAddr: tcpAddr, Network: tcpAddr.Network()}, 0},
	}
	for i, tc := range testcases {
		f := tc.conn.pexPeerFlags()
		qt.Assert(t, qt.Equals(f, tc.f), qt.Commentf("%v", i))
	}
}

func TestConnPexEvent(t *testing.T) {
	var (
		udpAddr     = &net.UDPAddr{IP: net.IPv6loopback, Port: 4848}
		tcpAddr     = &net.TCPAddr{IP: net.IPv6loopback, Port: 4848}
		dialTcpAddr = &net.TCPAddr{IP: net.IPv6loopback, Port: 4747}
		dialUdpAddr = &net.UDPAddr{IP: net.IPv6loopback, Port: 4747}
	)
	testcases := []struct {
		t pexEventType
		c *PeerConn
		e pexEvent
	}{
		{
			pexAdd,
			&PeerConn{RemoteAddr: udpAddr, Network: udpAddr.Network()},
			pexEvent{pexAdd, udpAddr.AddrPort(), pp.PexSupportsUtp, nil},
		},
		{
			pexDrop,
			&PeerConn{
				RemoteAddr: tcpAddr, Network: tcpAddr.Network(), outgoing: true, peerExtendedHandshake: peerExtendedHandshake{PeerListenPort: dialTcpAddr.Port},
			},
			pexEvent{pexDrop, tcpAddr.AddrPort(), pp.PexOutgoingConn, nil},
		},
		{
			pexAdd,
			&PeerConn{
				RemoteAddr: tcpAddr, Network: tcpAddr.Network(), peerExtendedHandshake: peerExtendedHandshake{PeerListenPort: dialTcpAddr.Port},
			},
			pexEvent{pexAdd, dialTcpAddr.AddrPort(), 0, nil},
		},
		{
			pexDrop,
			&PeerConn{
				RemoteAddr: udpAddr, Network: udpAddr.Network(), peerExtendedHandshake: peerExtendedHandshake{PeerListenPort: dialUdpAddr.Port},
			},
			pexEvent{pexDrop, dialUdpAddr.AddrPort(), pp.PexSupportsUtp, nil},
		},
	}
	for i, tc := range testcases {
		t.Run(fmt.Sprintf("%v", i), func(t *testing.T) {
			e, err := tc.c.pexEvent(tc.t)
			qt.Assert(t, qt.IsNil(err))
			qt.Check(t, qt.Equals(e, tc.e))
		})
	}
}

func TestHaveAllThenBitfield(t *testing.T) {
	cl := newTestingClient(t)
	tt := cl.newTorrentForTesting()
	//pc := cl.newConnection(nil, newConnectionOpts{})
	pc := PeerConn{
		wireState: new(peerWire.NewState()),
		t:         tt,
	}
	tt.conns[&pc] = struct{}{}
	g.InitNew(&pc.callbacks)
	qt.Assert(t, qt.IsNil(pc.onPeerSentHaveAll()))
	qt.Check(t, qt.DeepEquals(pc.t.connsWithAllPieces, map[*PeerConn]struct{}{&pc: {}}))
	pc.peerSentBitfield([]bool{false, false, true, false, true, true, false, false})
	qt.Check(t, qt.Equals(pc.wireState.PeerMinPieces(), 6))
	qt.Check(t, qt.HasLen(pc.t.connsWithAllPieces, 0))
	qt.Assert(t, qt.IsNil(pc.t.setInfoUnlocked(&metainfo.Info{
		Name:        "herp",
		Length:      7,
		PieceLength: 1,
		Pieces:      make([]byte, pieceHash.Size()*7),
	})))
	qt.Check(t, qt.Equals(tt.numPieces(), 7))
	qt.Check(t, qt.DeepEquals(tt.pieceAvailabilityRuns(), []pieceAvailabilityRun{
		// The last element of the bitfield is irrelevant, as the Torrent actually only has 7
		// pieces.
		{2, 0}, {1, 1}, {1, 0}, {2, 1}, {1, 0},
	}))
}

func TestApplyRequestStateWriteBufferConstraints(t *testing.T) {
	qt.Check(t, qt.Equals(interestedMsgLen, 5))
	qt.Check(t, qt.Equals(requestMsgLen, 17))
	qt.Check(t, qt.IsTrue(maxLocalToRemoteRequests >= 8))
	t.Logf("max local to remote requests: %v", maxLocalToRemoteRequests)
}

func peerConnForPreferredNetworkDirection(
	localPeerId, remotePeerId int,
	outgoing, utp, ipv6 bool,
) *PeerConn {
	pc := PeerConn{wireState: new(peerWire.NewState())}
	pc.outgoing = outgoing
	if utp {
		pc.Network = "udp"
	}
	if ipv6 {
		pc.RemoteAddr = &net.TCPAddr{IP: net.ParseIP("::420")}
	} else {
		pc.RemoteAddr = &net.TCPAddr{IP: net.IPv4(1, 2, 3, 4)}
	}
	binary.BigEndian.PutUint64(pc.PeerID[:], uint64(remotePeerId))
	cl := Client{}
	binary.BigEndian.PutUint64(cl.peerID[:], uint64(localPeerId))
	pc.t = &Torrent{cl: &cl}
	return &pc
}

func TestPreferredNetworkDirection(t *testing.T) {
	pc := peerConnForPreferredNetworkDirection

	// Prefer outgoing to lower peer ID

	qt.Check(t,
		qt.IsFalse(pc(1, 2, true, false, false).hasPreferredNetworkOver(pc(1, 2, false, false, false))),
	)
	qt.Check(t,
		qt.IsTrue(pc(1, 2, false, false, false).hasPreferredNetworkOver(pc(1, 2, true, false, false))),
	)
	qt.Check(t,
		qt.IsFalse(pc(2, 1, false, false, false).hasPreferredNetworkOver(pc(2, 1, true, false, false))),
	)

	// Don't prefer uTP
	qt.Check(t,
		qt.IsFalse(pc(1, 2, false, true, false).hasPreferredNetworkOver(pc(1, 2, false, false, false))),
	)
	// Prefer IPv6
	qt.Check(t,
		qt.IsFalse(pc(1, 2, false, false, false).hasPreferredNetworkOver(pc(1, 2, false, false, true))),
	)
	// No difference
	qt.Check(t,
		qt.IsFalse(pc(1, 2, false, false, false).hasPreferredNetworkOver(pc(1, 2, false, false, false))),
	)
}

func TestReceiveLargeRequest(t *testing.T) {
	cl := newTestingClient(t)
	pc := cl.newConnection(nil, newConnectionOpts{network: "test"})
	tor := cl.newTorrentForTesting()
	tor.info = &metainfo.Info{PieceLength: 3 << 20}
	pc.setTorrent(tor)
	tor._completedPieces.Add(0)
	pc.testHandshook(cl, pp.NewPeerExtensionBytes(pp.ExtensionBitFast), PeerID{})
	pc.wireState.SentUnchoke()
	pc.initMessageWriter()
	req := Request{}
	req.Length = defaultChunkSize
	qt.Assert(t, qt.IsTrue(pc.fastEnabled()))
	qt.Check(t, qt.IsNil(pc.onReadRequest(req, false)))
	qt.Check(t, qt.HasLen(pc.unreadPeerRequests, 1))
	req.Length = 2 << 20
	qt.Check(t, qt.IsNil(pc.onReadRequest(req, false)))
	qt.Check(t, qt.HasLen(pc.unreadPeerRequests, 2))
	for r := range pc.wireState.PeerRequests() {
		pc.onPeerSentCancel(r)
	}
	// The cancels were answered with rejects.
	pc.messageWriter.writeBuffer.Reset()
	pc.t.cl.config.UploadRateLimiter = rate.NewLimiter(1, defaultChunkSize)
	req.Length = defaultChunkSize
	qt.Check(t, qt.IsNil(pc.onReadRequest(req, false)))
	qt.Check(t, qt.HasLen(pc.unreadPeerRequests, 1))
	req.Length = 2 << 20
	qt.Check(t, qt.IsNil(pc.onReadRequest(req, false)))
	qt.Check(t, qt.Equals(pc.messageWriter.writeBuffer.Len(), 17))
}

func TestChunkOverflowsPiece(t *testing.T) {
	check := func(begin, length, limit pp.Integer, expected bool) {
		qt.Check(t, qt.Equals(chunkOverflowsPiece(ChunkSpec{begin, length}, limit), expected))
	}
	check(2, 3, 1, true)
	check(2, pp.IntegerMax, 1, true)
	check(2, pp.IntegerMax, 3, true)
	check(2, pp.IntegerMax, pp.IntegerMax, true)
	check(2, pp.IntegerMax-2, pp.IntegerMax, false)
}

// In a v2 or hybrid torrent every file starts on a piece boundary, and libtorrent treats the gap
// after a file's data as zero padding up to the piece length. It requests whole blocks that run into
// the gap, which must be served with zeros rather than refused.
func TestServePeerRequestsIntoV2PiecePadding(t *testing.T) {
	const pieceLen = 4 * defaultChunkSize
	// a.bin ends inside the second block of its piece. b.bin is the last file and ends inside the
	// third block of its second piece.
	// Bytes that depend on their offset and are never zero, so a wrong offset or missing padding shows.
	fileData := func(n, seed int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte((i+seed)%251 + 1)
		}
		return b
	}
	a := fileData(defaultChunkSize+3000, 0)
	b := fileData(pieceLen+2*defaultChunkSize+5000, 100)
	cfg := TestingConfig(t)
	tree := metainfo.FileTree{Dir: map[string]metainfo.FileTree{}}
	pieceLayers := map[string]string{}
	for name, data := range map[string][]byte{"a.bin": a, "b.bin": b} {
		path := filepath.Join(cfg.DataDir, "v2pad", name)
		qt.Assert(t, qt.IsNil(os.MkdirAll(filepath.Dir(path), 0o755)))
		qt.Assert(t, qt.IsNil(os.WriteFile(path, data, 0o644)))
		root, layer := v2FileHashes(data, pieceLen)
		tree.Dir[name] = metainfo.FileTree{File: metainfo.FileTreeFile{
			Length:     int64(len(data)),
			PiecesRoot: string(root[:]),
		}}
		if layer != nil {
			pieceLayers[string(root[:])] = string(layer)
		}
	}
	infoBytes, err := bencode.Marshal(&metainfo.Info{
		Name:        "v2pad",
		PieceLength: pieceLen,
		MetaVersion: 2,
		FileTree:    tree,
	})
	qt.Assert(t, qt.IsNil(err))
	cl, err := NewClient(cfg)
	qt.Assert(t, qt.IsNil(err))
	defer cl.Close()
	tt, err := cl.AddTorrent(&metainfo.MetaInfo{InfoBytes: infoBytes, PieceLayers: pieceLayers})
	qt.Assert(t, qt.IsNil(err))
	<-tt.GotInfo()
	qt.Assert(t, qt.IsNil(tt.VerifyData()))
	qt.Assert(t, qt.IsTrue(tt.Complete().Bool()))

	pc := cl.newConnection(nil, newConnectionOpts{network: "test"})
	pc.setTorrent(tt)
	pc.wireState.SentUnchoke()
	zeros := make([]byte, defaultChunkSize)
	for _, c := range []struct {
		r    Request
		want []byte
	}{
		// A block of data only.
		{
			Request{Index: 1, ChunkSpec: ChunkSpec{Begin: defaultChunkSize, Length: defaultChunkSize}},
			b[defaultChunkSize : 2*defaultChunkSize],
		},
		// The block where a.bin ends.
		{
			Request{Index: 0, ChunkSpec: ChunkSpec{Begin: defaultChunkSize, Length: defaultChunkSize}},
			append(slices.Clone(a[defaultChunkSize:]), zeros[3000:]...),
		},
		// A block of padding only.
		{
			Request{Index: 0, ChunkSpec: ChunkSpec{Begin: 3 * defaultChunkSize, Length: defaultChunkSize}},
			zeros,
		},
		// The block where b.bin, the last file, ends.
		{
			Request{Index: 2, ChunkSpec: ChunkSpec{Begin: 2 * defaultChunkSize, Length: defaultChunkSize}},
			append(slices.Clone(b[pieceLen+2*defaultChunkSize:]), zeros[5000:]...),
		},
	} {
		qt.Check(t, qt.IsNil(pc.onReadRequest(c.r, false)), qt.Commentf("%v", c.r))
		qt.Check(t, qt.IsTrue(pc.unreadPeerRequest(c.r)), qt.Commentf("%v not accepted", c.r))
		// A pooled buffer can still hold another block's data. Several rounds, since the race
		// detector makes the pool drop some buffers.
		for range 8 {
			dirty := tt.chunkPool.Get()
			for i := range *dirty {
				(*dirty)[i] = 0xff
			}
			tt.chunkPool.Put(dirty)
			prd, err := pc.readPeerRequestData(c.r)
			qt.Assert(t, qt.IsNil(err), qt.Commentf("%v", c.r))
			qt.Assert(t, qt.DeepEquals(prd.buf, c.want), qt.Commentf("%v", c.r))
			pc.releasePeerRequestData(prd)
		}
	}
	// A block that runs past the piece length is still refused.
	r := Request{Index: 0, ChunkSpec: ChunkSpec{Begin: pieceLen - 1000, Length: defaultChunkSize}}
	qt.Check(t, qt.IsNotNil(pc.onReadRequest(r, false)))
}

// A v1 torrent's last piece is really short, so a block past its end is still refused.
func TestPeerRequestPastV1LastPieceRefused(t *testing.T) {
	cl := newTestingClient(t)
	tor := cl.newTorrentForTesting()
	qt.Assert(t, qt.IsNil(tor.setInfoUnlocked(&metainfo.Info{
		Pieces:      make([]byte, 2*metainfo.HashSize),
		PieceLength: 2 * defaultChunkSize,
		Length:      2*defaultChunkSize + 100,
		Name:        "test",
	})))
	tor._completedPieces.Add(1)
	pc := cl.newConnection(nil, newConnectionOpts{network: "test"})
	pc.setTorrent(tor)
	pc.wireState.SentUnchoke()
	qt.Check(t, qt.IsNil(pc.onReadRequest(Request{Index: 1, ChunkSpec: ChunkSpec{Begin: 0, Length: 100}}, false)))
	qt.Check(t, qt.IsNotNil(pc.onReadRequest(Request{Index: 1, ChunkSpec: ChunkSpec{Begin: 0, Length: defaultChunkSize}}, false)))
}

// TestServePeerRequestTorrentClosedStorageReadFails verifies that servePeerRequest does not panic
// when a storage read fails after the torrent has been closed. Previously, peerRequestDataReadFailed
// returned early on a closed torrent without removing the outstanding peer request,
// violating the invariant checked by the deferred assertion in servePeerRequest.
func TestServePeerRequestTorrentClosedStorageReadFails(t *testing.T) {
	var cl Client
	cfg := TestingConfig(t)
	ts := &torrentStorage{}
	cfg.DefaultStorage = &torrentStorageClient{ts: ts}
	cl.init(cfg)
	t.Cleanup(func() { cl.Close() })

	tor, _ := cl.AddTorrentOpt(AddTorrentOpts{
		InfoHash:                 testingTorrentInfoHash,
		Storage:                  &torrentStorageClient{ts: ts},
		DisableInitialPieceCheck: true,
	})
	qt.Assert(t, qt.IsNil(tor.setInfoUnlocked(&metainfo.Info{
		Pieces:      make([]byte, metainfo.HashSize),
		PieceLength: 1,
		Length:      1,
		Name:        "test",
	})))

	pc := cl.newConnection(nil, newConnectionOpts{network: "test"})
	pc.setTorrent(tor)
	pc.t.chunkSize = 1

	req := Request{Index: 0, ChunkSpec: ChunkSpec{Begin: 0, Length: 1}}
	pc.wireState.SentUnchoke()
	pc.wireState.RecvRequest(req, 1)
	pc.addPeerRequest(req)

	// Simulate the torrent being dropped while the connection is still active.
	tor.Drop()

	pc.locker().Lock()
	defer pc.locker().Unlock()
	pc.servePeerRequest(req)

	qt.Check(t, qt.IsFalse(pc.unreadPeerRequest(req)))
	// The request is outstanding on the wire until the conn closes, and then wireState goes.
	qt.Check(t, qt.IsTrue(pc.havePeerRequest(req)))
	pc.onWireClosed("test")
	qt.Check(t, qt.IsNil(pc.wireState))
	qt.Check(t, qt.HasLen(pc.readyPeerRequests, 0))
}

func outstandingChunkPoolBuffers() int64 {
	v := expvar.Get("torrentChunkBuffersOutstanding")
	if v == nil {
		return 0
	}
	return v.(*expvar.Int).Value()
}

func TestPeerConnPeerRequestDataLifecycle(t *testing.T) {
	newConn := func(t *testing.T, storage storage.ClientImpl) (*PeerConn, Request, int64) {
		var cl Client
		cfg := TestingConfig(t)
		cfg.DefaultStorage = storage
		cl.init(cfg)
		t.Cleanup(func() { cl.Close() })
		tor, _ := cl.AddTorrentOpt(AddTorrentOpts{
			InfoHash:                 testingTorrentInfoHash,
			Storage:                  storage,
			DisableInitialPieceCheck: true,
		})
		qt.Assert(t, qt.IsNil(tor.setInfoUnlocked(&metainfo.Info{
			Pieces:      make([]byte, metainfo.HashSize),
			PieceLength: 1,
			Length:      1,
			Name:        "test",
		})))
		pc := cl.newConnection(nil, newConnectionOpts{network: "test"})
		pc.setTorrent(tor)
		pc.t.chunkSize = 1
		return pc, Request{Index: 0, ChunkSpec: ChunkSpec{Begin: 0, Length: 1}}, outstandingChunkPoolBuffers()
	}

	t.Run("close", func(t *testing.T) {
		pc, r, baseline := newConn(t, &torrentStorageClient{ts: &torrentStorage{}})
		prd := pc.getPeerRequestData(r.Length.Int())
		g.MakeMapIfNil(&pc.readyPeerRequests)
		pc.readyPeerRequests[r] = prd
		pc.close()
		qt.Check(t, qt.Equals(outstandingChunkPoolBuffers(), baseline))
	})

	t.Run("cancel", func(t *testing.T) {
		pc, r, baseline := newConn(t, &torrentStorageClient{ts: &torrentStorage{}})
		prd := pc.getPeerRequestData(r.Length.Int())
		pc.wireState.SentUnchoke()
		pc.wireState.RecvRequest(r, 1)
		g.MakeMapIfNil(&pc.readyPeerRequests)
		pc.readyPeerRequests[r] = prd
		pc.onPeerSentCancel(r)
		qt.Check(t, qt.Equals(outstandingChunkPoolBuffers(), baseline))
	})

	t.Run("choke cleanup", func(t *testing.T) {
		pc, r, baseline := newConn(t, &torrentStorageClient{ts: &torrentStorage{}})
		prd := pc.getPeerRequestData(r.Length.Int())
		pc.wireState.SentUnchoke()
		pc.wireState.RecvRequest(r, 1)
		g.MakeMapIfNil(&pc.readyPeerRequests)
		pc.readyPeerRequests[r] = prd
		// Choking a peer without the fast extension discards its requests.
		pc.choke(func(pp.Message) bool { return true })
		qt.Check(t, qt.HasLen(pc.readyPeerRequests, 0))
		qt.Check(t, qt.Equals(outstandingChunkPoolBuffers(), baseline))
	})

	t.Run("unwanted completed read", func(t *testing.T) {
		pc, r, baseline := newConn(t, benchmarkUploadStorage{})
		pc.wireState.SentUnchoke()
		pc.wireState.RecvRequest(r, 1)
		pc.addPeerRequest(r)
		prd, err := pc.readPeerRequestData(r)
		qt.Assert(t, qt.IsNil(err))
		pc.onPeerSentCancel(r)
		pc.releasePeerRequestData(prd)
		qt.Check(t, qt.Equals(outstandingChunkPoolBuffers(), baseline))
	})

	t.Run("read error", func(t *testing.T) {
		pc, r, baseline := newConn(t, &torrentStorageClient{ts: &torrentStorage{}})
		_, err := pc.readPeerRequestData(r)
		qt.Assert(t, qt.IsNotNil(err))
		qt.Check(t, qt.Equals(outstandingChunkPoolBuffers(), baseline))
	})
}

// Storage that serves piece data without touching the filesystem, for upload benchmarking.
type benchmarkUploadStorage struct{}

func (me benchmarkUploadStorage) OpenTorrent(
	context.Context, *metainfo.Info, metainfo.Hash,
) (storage.TorrentImpl, error) {
	return storage.TorrentImpl{
		Piece:     func(metainfo.Piece) storage.PieceImpl { return me },
		NewReader: func() storage.TorrentReader { return me },
		Close:     func() error { return nil },
	}, nil
}

func (benchmarkUploadStorage) ReadAt(b []byte, _ int64) (int, error)  { return len(b), nil }
func (benchmarkUploadStorage) WriteAt(b []byte, _ int64) (int, error) { return len(b), nil }
func (benchmarkUploadStorage) Close() error                           { return nil }
func (benchmarkUploadStorage) MarkComplete() error                    { return nil }
func (benchmarkUploadStorage) MarkNotComplete() error                 { return nil }

func (benchmarkUploadStorage) Completion() storage.Completion {
	return storage.Completion{Complete: true, Ok: true}
}

// Serves peer requests the way the peer request server and the writer do.
func BenchmarkServePeerRequests(b *testing.B) {
	var cl Client
	cfg := TestingConfig(b)
	cfg.MaxAllocPeerRequestDataPerConn = 1 << 20
	cl.init(cfg)
	t, _ := cl.AddTorrentOpt(AddTorrentOpts{
		InfoHash:                 testingTorrentInfoHash,
		Storage:                  benchmarkUploadStorage{},
		DisableInitialPieceCheck: true,
	})
	qt.Assert(b, qt.IsNil(t.setInfoUnlocked(&metainfo.Info{
		Pieces:      make([]byte, 20),
		Length:      1 << 20,
		PieceLength: 1 << 20,
	})))
	cn := cl.newConnection(nil, newConnectionOpts{network: "test"})
	cn.setTorrent(t)
	cn.testHandshook(&cl, pp.NewPeerExtensionBytes(pp.ExtensionBitFast), PeerID{})
	cn.wireState.SentUnchoke()
	cn.initMessageWriter()
	// Marshals the message like the real writer, then drops it so the buffer doesn't grow.
	writeAndDiscard := func(msg pp.Message) bool {
		mw := &cn.messageWriter
		qt.Assert(b, qt.IsNil(mw.writeToBuffer(msg)))
		mw.writeBuffer.Reset()
		return true
	}
	req := Request{ChunkSpec: ChunkSpec{Length: defaultChunkSize}}
	b.SetBytes(int64(req.Length))
	b.ReportAllocs()
	cn.locker().Lock()
	defer cn.locker().Unlock()
	for i := range b.N {
		req.Begin = pp.Integer(i%64) * defaultChunkSize
		qt.Assert(b, qt.IsNil(cn.onReadRequest(req, false)))
		cn.servePeerRequest(req)
		qt.Assert(b, qt.IsTrue(g.MapContains(cn.readyPeerRequests, req)))
		cn.sendChunk(req, writeAndDiscard)
	}
}

// Returns a conn on a v2 torrent with one file of numPieces pieces whose piece layer is
// pieceHashes, having sent hash requests for each of reqs.
func newV2HashesTestConn(pieceHashes [][32]byte, reqs ...pp.Message) *PeerConn {
	numPieces := len(pieceHashes)
	piecesRoot := infohash_v2.T(merkle.Root(pieceHashes))
	cl := &Client{}
	tor := &Torrent{
		cl:        cl,
		chunkSize: defaultChunkSize,
		info: &metainfo.Info{
			PieceLength: 1,
			Pieces:      make([]byte, numPieces*metainfo.HashSize),
		},
		pieces: make([]pieceState, numPieces),
		files: &[]*File{{
			length:     int64(numPieces),
			fi:         metainfo.FileInfo{Length: int64(numPieces), PiecesRoot: g.Some(piecesRoot)},
			piecesRoot: g.Some(piecesRoot),
		}},
	}
	(*tor.files)[0].t = tor
	cn := &PeerConn{
		wireState: new(peerWire.NewState()),
		cl:        cl,
		t:         tor,
	}
	for _, r := range reqs {
		r.PiecesRoot = piecesRoot
		cn.wireState.SentHashRequest(peerWire.HashRequestFromMessage(&r))
	}
	return cn
}

// Wrong piece layer hashes can only be detected once all of a file's hashes have arrived, and
// must then be treated as a protocol error rather than silently re-requested.
func TestPeerConnRejectsWrongHashes(t *testing.T) {
	pieceHashes := [][32]byte{{1}, {2}, {3}, {4}}
	for _, correct := range []bool{false, true} {
		parts := []pp.Message{
			{Type: pp.Hashes, Index: 0, Length: 2},
			{Type: pp.Hashes, Index: 2, Length: 2},
		}
		cn := newV2HashesTestConn(pieceHashes, parts...)
		piecesRoot := (*cn.t.files)[0].piecesRoot.Unwrap()
		for i := range parts {
			parts[i].PiecesRoot = piecesRoot
			parts[i].Hashes = slices.Clone(pieceHashes[parts[i].Index : parts[i].Index+parts[i].Length])
		}
		if !correct {
			parts[1].Hashes[1] = [32]byte{5}
		}
		qt.Assert(t, qt.IsNil(cn.onReadHashes(&parts[0])))
		qt.Check(t, qt.IsNil(cn.t.pieces[0].hashV2), qt.Commentf("set before all hashes arrived"))
		err := cn.onReadHashes(&parts[1])
		qt.Check(t, qt.Equals(cn.wireState.NumFilesReceivingHashes(), 0))
		if correct {
			qt.Assert(t, qt.IsNil(err))
			for i := range pieceHashes {
				qt.Check(t, qt.DeepEquals(cn.t.pieces[i].hashV2, &pieceHashes[i]))
			}
		} else {
			qt.Assert(t, qt.IsNotNil(err))
			qt.Check(t, qt.StringContains(err.Error(), "piece hashes for file"))
			for i := range pieceHashes {
				qt.Check(t, qt.IsNil(cn.t.pieces[i].hashV2))
			}
		}
	}
}

// Completes the BEP 3 handshake for a conn made without one, as if the peer sent peerBits and id.
func (pc *PeerConn) testHandshook(cl *Client, peerBits pp.PeerExtensionBits, id PeerID) {
	peerWire.RecvHandshake(&pc.peerHandshake, pp.HandshakeResult{PeerExtensionBits: peerBits, PeerID: id})
	pc.wireState.Handshook(cl.config.Extensions, pc.peerHandshake)
}

// Closing a conn undoes its requests in the Torrent, so other peers can take them.
func TestCloseUndoesRequests(t *testing.T) {
	var cl Client
	cfg := TestingConfig(t)
	cl.init(cfg)
	t.Cleanup(func() { cl.Close() })
	tor, _ := cl.AddTorrentOpt(AddTorrentOpts{
		InfoHash:                 testingTorrentInfoHash,
		Storage:                  &torrentStorageClient{ts: &torrentStorage{}},
		DisableInitialPieceCheck: true,
	})
	qt.Assert(t, qt.IsNil(tor.setInfoUnlocked(&metainfo.Info{
		Pieces:      make([]byte, metainfo.HashSize),
		PieceLength: 1,
		Length:      1,
		Name:        "test",
	})))
	pc := cl.newConnection(nil, newConnectionOpts{network: "test"})
	pc.setTorrent(tor)
	pc.t.chunkSize = 1
	var deleted []Request
	pc.callbacks = &Callbacks{DeletedRequest: []func(PeerRequestEvent){func(e PeerRequestEvent) {
		deleted = append(deleted, e.Request)
	}}}
	cl.lock()
	const r RequestIndex = 0
	pc.wireState.SentRequest(tor.requestIndexToRequest(r))
	pc.requestIndexes().Requests.Add(r)
	tor.requestState[r] = requestState{peer: weak.Make(pc), when: time.Now()}
	qt.Check(t, qt.Equals(tor.requestingPeer(r), pc))
	pc.close()
	qt.Check(t, qt.IsNil(pc.wireState))
	qt.Check(t, qt.IsNil(tor.requestingPeer(r)))
	qt.Check(t, qt.HasLen(tor.requestState, 0))
	qt.Check(t, qt.DeepEquals(deleted, []Request{tor.requestIndexToRequest(r)}))
	cl.unlock()
	qt.Check(t, qt.Equals(pc.PeerPieces().GetCardinality(), 0))
}

// Each message written is counted once, under its type's key.
func TestMessagesWrittenOfTypeCounter(t *testing.T) {
	qt.Check(t, qt.Equals(messagesWrittenOfTypeKeys[pp.Choke], "messages written of type Choke"))
	qt.Check(t, qt.Equals(messagesWrittenOfTypeKeys[200], "messages written of type MessageType(200)"))
	cl := newTestingClient(t)
	c := cl.newConnection(nil, newConnectionOpts{network: "test"})
	c.setTorrent(cl.newTorrentForTesting())
	c.initMessageWriter()
	cl.lock()
	defer cl.unlock()
	// The counter is process wide, so compare it before and after.
	count := func() (n int64) {
		if v, ok := torrent.Get(messagesWrittenOfTypeKeys[pp.Choke]).(*expvar.Int); ok {
			n = v.Value()
		}
		return
	}
	before := count()
	c.write(pp.Message{Type: pp.Choke})
	qt.Check(t, qt.Equals(count()-before, int64(1)))
}

func TestReadLoopReaderReuse(t *testing.T) {
	br := getReadLoopReader(strings.NewReader("first"))
	b, err := io.ReadAll(br)
	if err != nil || string(b) != "first" {
		t.Fatalf("got %q, %v", b, err)
	}
	putReadLoopReader(br)
	br = getReadLoopReader(strings.NewReader("second"))
	defer putReadLoopReader(br)
	if br.Size() != 1<<17 {
		t.Fatalf("buffer size %d", br.Size())
	}
	b, err = io.ReadAll(br)
	if err != nil || string(b) != "second" {
		t.Fatalf("got %q, %v", b, err)
	}
}
