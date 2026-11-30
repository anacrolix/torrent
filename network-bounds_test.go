package torrent

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"math"
	"net"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/go-quicktest/qt"

	"github.com/anacrolix/torrent/bencode"
	peerWire "github.com/anacrolix/torrent/internal/peer-wire"
	"github.com/anacrolix/torrent/internal/testutil"
	"github.com/anacrolix/torrent/metainfo"
	pp "github.com/anacrolix/torrent/peer_protocol"
	utHolepunch "github.com/anacrolix/torrent/peer_protocol/ut-holepunch"
)

// Returns a conn on the greeting torrent with the client locked. The torrent has its info if
// haveInfo.
func newNetworkBoundsTestConn(t *testing.T, cfg *ClientConfig, haveInfo bool) (*Torrent, *PeerConn) {
	cl, err := NewClient(cfg)
	qt.Assert(t, qt.IsNil(err))
	t.Cleanup(func() { cl.Close() })
	mi := testutil.GreetingMetaInfo()
	tt, _ := cl.AddTorrentInfoHash(mi.HashInfoBytes())
	cl.lock()
	t.Cleanup(cl.unlock)
	if haveInfo {
		qt.Assert(t, qt.IsNil(tt.setInfoBytesLocked(mi.InfoBytes, nil)))
	}
	ours, theirs := net.Pipe()
	t.Cleanup(func() { theirs.Close() })
	go io.Copy(io.Discard, theirs)
	c := cl.newConnection(ours, newConnectionOpts{network: "test"})
	c.setTorrent(tt)
	c.startMessageWriter()
	t.Cleanup(func() { c.closed.Set() })
	return tt, c
}

// metadata_size used to be checked after truncating to uint32, so sizes that truncate to something
// small passed, and make() panicked (negative) or allocated gigabytes.
func TestExtendedHandshakeBadMetadataSize(t *testing.T) {
	for _, size := range []int64{
		-1,
		-(1 << 32) + 5,
		1<<32 + 5,
		int64(maxMetadataSize) + 1,
	} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			tt, c := newNetworkBoundsTestConn(t, TestingConfig(t), false)
			payload := fmt.Appendf(nil, "d13:metadata_sizei%dee", size)
			err := c.onReadExtendedMsg(pp.HandshakeExtendedID, payload)
			qt.Check(t, qt.IsNotNil(err))
			qt.Check(t, qt.Equals(tt.metadataSize(), 0))
		})
	}
}

// Received chunks must match the request exactly. Oversized or misaligned chunks used to be written
// past the end of the piece, panicking in storage.
func TestReceiveChunkMustMatchRequest(t *testing.T) {
	for _, tc := range []struct {
		name  string
		begin pp.Integer
		len   int
	}{
		{"oversized", 0, 100},
		{"misaligned", 1, 4},
		{"short", 0, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tt, c := newNetworkBoundsTestConn(t, TestingConfig(t), true)
			qt.Assert(t, qt.Equals(tt.pieceLength(0), pp.Integer(5)))
			ri := tt.requestIndexFromRequest(Request{Index: 0})
			c.wireState.ExpectChunk(tt.requestIndexToRequest(ri))
			err := c.receiveChunk(&pp.Message{
				Type:  pp.Piece,
				Index: 0,
				Begin: tc.begin,
				Piece: make([]byte, tc.len),
			})
			qt.Check(t, qt.IsNotNil(err))
		})
	}
}

// Hash requests before we have the info used to dereference the nil info.
func TestHashRequestBeforeInfo(t *testing.T) {
	_, c := newNetworkBoundsTestConn(t, TestingConfig(t), false)
	err := c.onHashRequest(&pp.Message{Type: pp.HashRequest, Length: 2})
	qt.Check(t, qt.IsNotNil(err))
}

func TestRequestedChunkLengthKeyBounded(t *testing.T) {
	qt.Check(t, qt.Equals(requestedChunkLengthKey(1<<14), "16384"))
	qt.Check(t, qt.Equals(requestedChunkLengthKey(1<<14+1), "other"))
	qt.Check(t, qt.Equals(requestedChunkLengthKey(0), "other"))
	// Every power of two keeps the formatted length as its own key, and a value just below one doesn't.
	for i := range 32 {
		l := pp.Integer(1) << i
		qt.Check(t, qt.Equals(requestedChunkLengthKey(l), strconv.FormatUint(uint64(l), 10)))
		if i > 1 {
			qt.Check(t, qt.Equals(requestedChunkLengthKey(l-1), "other"))
		}
	}
}

// Peers can repeat the extended handshake with new extension names each time.
func TestPeerExtensionNamesBounded(t *testing.T) {
	cfg := TestingConfig(t)
	// Pipe conns have no remote address for PEX.
	cfg.DisablePEX = true
	_, c := newNetworkBoundsTestConn(t, cfg, false)
	for i := range 4 {
		m := make(map[pp.ExtensionName]pp.ExtensionNumber)
		for j := range maxPeerExtensionNames {
			m[pp.ExtensionName(fmt.Sprintf("x%d-%d", i, j))] = 1
		}
		err := c.onReadExtendedMsg(
			pp.HandshakeExtendedID,
			bencode.MustMarshal(pp.ExtendedHandshakeMessage{M: m}))
		qt.Assert(t, qt.IsNil(err))
	}
	qt.Check(t, qt.Equals(len(c.PeerExtensionIDs), maxPeerExtensionNames))
	peersSupportingExtension.mu.Lock()
	defer peersSupportingExtension.mu.Unlock()
	qt.Check(t, qt.IsTrue(len(peersSupportingExtension.keys) <= maxBoundedExpvarMapKeys))
}

// Any peer can send ut_holepunch connects for any address, and they skip the dial rate limiter.
func TestHolepunchConnectRespectsHalfOpenLimit(t *testing.T) {
	cfg := TestingConfig(t)
	cfg.HalfOpenConnsPerTorrent = 2
	tt, c := newNetworkBoundsTestConn(t, cfg, true)
	for i := range 10 {
		err := tt.handleReceivedUtHolepunchMsg(utHolepunch.Msg{
			MsgType:  utHolepunch.Connect,
			AddrPort: netip.AddrPortFrom(netip.AddrFrom4([4]byte{192, 0, 2, byte(i + 1)}), 1),
		}, c)
		qt.Assert(t, qt.IsNil(err))
	}
	qt.Check(t, qt.Equals(len(tt.halfOpen), 2))
}

// The hash request range check must not wrap: index+length is computed in uint32 on the wire.
func TestHashRequestRangeDoesNotWrap(t *testing.T) {
	mi, err := metainfo.LoadFromFile("testdata/v2-multi-piece.torrent")
	qt.Assert(t, qt.IsNil(err))
	cl, err := NewClient(TestingConfig(t))
	qt.Assert(t, qt.IsNil(err))
	defer cl.Close()
	tt, err := cl.AddTorrent(mi)
	qt.Assert(t, qt.IsNil(err))
	<-tt.GotInfo()
	cl.lock()
	defer cl.unlock()
	c := cl.newConnection(nil, newConnectionOpts{network: "test"})
	c.setTorrent(tt)
	root := tt.Files()[0].piecesRoot.Unwrap()
	_, err = c.getHashes(&pp.Message{PiecesRoot: root, Index: 0, Length: 2})
	qt.Check(t, qt.IsNil(err))
	_, err = c.getHashes(&pp.Message{PiecesRoot: root, Index: math.MaxUint32, Length: 2})
	qt.Check(t, qt.IsNotNil(err))
}

// A peer's hash request for a file after an empty one, and its hash reply to ours, must not panic
// looking the file up by its pieces root, which empty files don't have.
func TestHashesForFileAfterEmptyFile(t *testing.T) {
	mi, err := metainfo.LoadFromFile("testdata/bittorrent-v2-test.torrent")
	qt.Assert(t, qt.IsNil(err))
	info, err := mi.UnmarshalInfo()
	qt.Assert(t, qt.IsNil(err))
	// Sorts before the torrent's other files.
	info.FileTree.Dir["0"] = metainfo.FileTree{}
	mi.InfoBytes = bencode.MustMarshal(&info)
	cl, err := NewClient(TestingConfig(t))
	qt.Assert(t, qt.IsNil(err))
	defer cl.Close()
	tt, err := cl.AddTorrent(mi)
	qt.Assert(t, qt.IsNil(err))
	<-tt.GotInfo()
	cl.lock()
	defer cl.unlock()
	files := tt.Files()
	qt.Assert(t, qt.IsFalse(files[0].piecesRoot.Ok))
	// Not the first file with a pieces root.
	last := files[len(files)-1]
	root := last.piecesRoot.Unwrap()
	var layer [][32]byte
	for b := []byte(mi.PieceLayers[string(root[:])]); len(b) > 0; b = b[32:] {
		layer = append(layer, [32]byte(b))
	}
	qt.Assert(t, qt.IsTrue(len(layer) > 8))
	c := cl.newConnection(nil, newConnectionOpts{network: "test"})
	c.setTorrent(tt)
	c.initMessageWriter()
	req := pp.Message{Type: pp.HashRequest, PiecesRoot: root, BaseLayer: c.hashesBaseLayer(), Length: 8}

	qt.Assert(t, qt.IsNil(c.onHashRequest(&req)))
	d := pp.Decoder{R: bufio.NewReader(bytes.NewReader(c.messageWriter.writeBuffer.Bytes())), MaxLength: 1 << 20}
	var resp pp.Message
	qt.Assert(t, qt.IsNil(d.Decode(&resp)))
	qt.Assert(t, qt.Equals(resp.Type, pp.Hashes))
	qt.Check(t, qt.DeepEquals(resp.Hashes, layer[:8]))

	// The same hashes as the peer's reply to our request.
	c.wireState.SentHashRequest(peerWire.HashRequestFromMessage(&req))
	qt.Check(t, qt.IsNil(c.onReadHashes(&resp)))
}

type pingCountingDhtServer struct {
	DhtServer
	pings chan *net.UDPAddr
}

func (me pingCountingDhtServer) Ping(addr *net.UDPAddr) {
	me.pings <- addr
}

// Each Port message used to start a DHT ping. Only the first on a conn should.
func TestPortMessagePingsOnce(t *testing.T) {
	cl, err := NewClient(TestingConfig(t))
	qt.Assert(t, qt.IsNil(err))
	defer cl.Close()
	ds := pingCountingDhtServer{pings: make(chan *net.UDPAddr, 10)}
	tt, _ := cl.AddTorrentInfoHash(testutil.GreetingMetaInfo().HashInfoBytes())
	cl.lock()
	defer cl.unlock()
	cl.dhtServers = append(cl.dhtServers, ds)
	defer func() { cl.dhtServers = nil }()
	c := cl.newConnection(nil, newConnectionOpts{
		network:    "tcp",
		remoteAddr: &net.TCPAddr{IP: net.IPv4(1, 2, 3, 4), Port: 5678},
	})
	c.setTorrent(tt)
	for range 3 {
		c.onPeerSentPort(6881)
	}
	select {
	case addr := <-ds.pings:
		qt.Check(t, qt.Equals(addr.String(), "1.2.3.4:6881"))
	case <-time.After(5 * time.Second):
		t.Fatal("no ping")
	}
	time.Sleep(50 * time.Millisecond)
	qt.Check(t, qt.HasLen(ds.pings, 0))
}

// Repeated extended handshakes must not list the conn for PEX again, or replace its PEX timer.
func TestRepeatedExtendedHandshakePex(t *testing.T) {
	tt, c := newNetworkBoundsTestConn(t, TestingConfig(t), false)
	c.RemoteAddr = &net.TCPAddr{IP: net.IPv4(1, 2, 3, 4), Port: 5678}
	c.Network = "tcp"
	c.LocalLtepProtocolMap = &tt.cl.defaultLocalLtepProtocolMap
	payload := bencode.MustMarshal(pp.ExtendedHandshakeMessage{
		M:    map[pp.ExtensionName]pp.ExtensionNumber{pp.ExtensionNamePex: 1},
		Port: 5678,
	})
	qt.Assert(t, qt.IsNil(c.onReadExtendedMsg(pp.HandshakeExtendedID, payload)))
	qt.Assert(t, qt.IsTrue(c.pex.IsEnabled()))
	timer := c.pex.timer
	for range 10 {
		qt.Assert(t, qt.IsNil(c.onReadExtendedMsg(pp.HandshakeExtendedID, payload)))
	}
	qt.Check(t, qt.Equals(c.pex.timer, timer))
	qt.Check(t, qt.Equals(tt.pex.nc, 1))
	qt.Check(t, qt.Equals(tt.pex.numPending(nil), 1))
}

// PEX enabled on a magnet's conn before the info arrives must be stopped if the info turns out to
// be private (BEP 27).
func TestPexDisabledWhenInfoIsPrivate(t *testing.T) {
	cl, err := NewClient(TestingConfig(t))
	qt.Assert(t, qt.IsNil(err))
	defer cl.Close()
	info, err := testutil.GreetingMetaInfo().UnmarshalInfo()
	qt.Assert(t, qt.IsNil(err))
	info.Private = new(bool)
	*info.Private = true
	infoBytes, err := bencode.Marshal(info)
	qt.Assert(t, qt.IsNil(err))
	tt, _ := cl.AddTorrentInfoHash(metainfo.HashBytes(infoBytes))
	cl.lock()
	defer cl.unlock()
	c := cl.newConnection(nil, newConnectionOpts{
		network:    "tcp",
		remoteAddr: &net.TCPAddr{IP: net.IPv4(1, 2, 3, 4), Port: 5678},
	})
	c.setTorrent(tt)
	c.initMessageWriter()
	c.LocalLtepProtocolMap = &cl.defaultLocalLtepProtocolMap
	qt.Assert(t, qt.IsNil(tt.addPeerConn(c)))
	qt.Assert(t, qt.IsNil(c.onReadExtendedMsg(pp.HandshakeExtendedID, bencode.MustMarshal(pp.ExtendedHandshakeMessage{
		M: map[pp.ExtensionName]pp.ExtensionNumber{pp.ExtensionNamePex: 1},
	}))))
	qt.Assert(t, qt.IsTrue(c.pex.IsEnabled()))
	qt.Assert(t, qt.IsNil(tt.setInfoBytesLocked(infoBytes, nil)))
	qt.Check(t, qt.IsFalse(c.pex.IsEnabled()))
	// A later handshake doesn't turn it back on.
	qt.Assert(t, qt.IsNil(c.onReadExtendedMsg(pp.HandshakeExtendedID, bencode.MustMarshal(pp.ExtendedHandshakeMessage{
		M: map[pp.ExtensionName]pp.ExtensionNumber{pp.ExtensionNamePex: 1},
	}))))
	qt.Check(t, qt.IsFalse(c.pex.IsEnabled()))
}

// One peer claiming a different metadata_size must not discard metadata progress made at the size
// other peers agree on.
func TestMetadataSizeNotResetByOnePeer(t *testing.T) {
	cl, err := NewClient(TestingConfig(t))
	qt.Assert(t, qt.IsNil(err))
	defer cl.Close()
	mi := testutil.GreetingMetaInfo()
	tt, _ := cl.AddTorrentInfoHash(mi.HashInfoBytes())
	cl.lock()
	defer cl.unlock()
	port := 1000
	newConn := func() *PeerConn {
		ours, theirs := net.Pipe()
		t.Cleanup(func() { theirs.Close() })
		go io.Copy(io.Discard, theirs)
		port++
		c := cl.newConnection(ours, newConnectionOpts{
			network:    "tcp",
			remoteAddr: &net.TCPAddr{IP: net.IPv4(1, 2, 3, 4), Port: port},
		})
		c.setTorrent(tt)
		c.startMessageWriter()
		c.LocalLtepProtocolMap = &cl.defaultLocalLtepProtocolMap
		tt.conns[c] = struct{}{}
		return c
	}
	handshake := func(c *PeerConn, size int) {
		qt.Assert(t, qt.IsNil(c.onReadExtendedMsg(pp.HandshakeExtendedID, bencode.MustMarshal(pp.ExtendedHandshakeMessage{
			M:            map[pp.ExtensionName]pp.ExtensionNumber{pp.ExtensionNameMetadata: 1},
			MetadataSize: size,
		}))))
	}
	realSize := len(mi.InfoBytes)
	a := newConn()
	handshake(a, realSize)
	qt.Assert(t, qt.HasLen(tt.metadataBytes, realSize))
	// Receive the only metadata piece but don't complete it yet.
	tt.saveMetadataPiece(0, mi.InfoBytes)
	b := newConn()
	handshake(b, realSize+1)
	qt.Check(t, qt.HasLen(tt.metadataBytes, realSize))
	qt.Check(t, qt.IsTrue(tt.haveMetadataPiece(0)))
	// Data for b's size isn't mixed into ours.
	b.wireState.SentMetadataRequest(0)
	payload := append(bencode.MustMarshal(pp.ExtendedMetadataRequestMsg{
		Piece:     0,
		TotalSize: realSize + 1,
		Type:      pp.DataMetadataExtensionMsgType,
	}), make([]byte, realSize+1)...)
	qt.Check(t, qt.IsNil(cl.gotMetadataExtensionMsg(payload, tt, b)))
	qt.Check(t, qt.DeepEquals(tt.metadataBytes, mi.InfoBytes))
	// Once more peers agree on another size, use it.
	handshake(newConn(), realSize+1)
	qt.Check(t, qt.HasLen(tt.metadataBytes, realSize+1))
	qt.Check(t, qt.IsFalse(tt.haveMetadataPiece(0)))
}

// Peers choose their reserved bytes freely, and each distinct value was a new expvar key.
func TestReservedBytesExpvarBounded(t *testing.T) {
	var m boundedExpvarMap
	for i := range maxBoundedExpvarMapKeys + 10 {
		m.addSafeKey(fmt.Sprintf("%016x", i))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	qt.Check(t, qt.Equals(len(m.keys), maxBoundedExpvarMapKeys))
	qt.Check(t, qt.Equals(m.Get("other").String(), "10"))
}

// A length prefix of 0xffffffff overflowed int on 32-bit platforms, so the message was reported
// as fully buffered. Run with GOARCH=386 to cover that.
func TestFullMessageBufferedMaxLength(t *testing.T) {
	r := bufio.NewReader(bytes.NewReader([]byte{0xff, 0xff, 0xff, 0xff, byte(pp.Piece)}))
	r.Peek(5)
	qt.Check(t, qt.IsFalse(fullMessageBuffered(r)))
}

// Pieces a peer claims before we have the info are trimmed to the piece count when we get it. Only
// the pieces it still claims after that count towards availability, so they can be taken back
// when it goes.
func TestPreInfoPiecesPastEndDontCountAsAvailable(t *testing.T) {
	cl, err := NewClient(TestingConfig(t))
	qt.Assert(t, qt.IsNil(err))
	defer cl.Close()
	mi := testutil.GreetingMetaInfo()
	info, err := mi.UnmarshalInfo()
	qt.Assert(t, qt.IsNil(err))
	tt, _ := cl.AddTorrentInfoHash(mi.HashInfoBytes())
	cl.lock()
	defer cl.unlock()
	c := cl.newConnection(nil, newConnectionOpts{
		network:    "tcp",
		remoteAddr: netip.AddrPortFrom(netip.AddrFrom4([4]byte{1, 2, 3, 4}), 5678),
	})
	c.setTorrent(tt)
	c.initMessageWriter()
	qt.Assert(t, qt.IsNil(tt.addPeerConn(c)))
	// As many pieces as the torrent has, but all but piece 0, and one past the end.
	for i := 1; i <= info.NumPieces(); i++ {
		qt.Assert(t, qt.IsNil(c.peerSentHave(i)))
	}
	qt.Assert(t, qt.IsNil(tt.setInfoBytesLocked(mi.InfoBytes, nil)))
	qt.Check(t, qt.Equals(tt.pieces[0].relativeAvailability, int32(0)))
	for i := 1; i < info.NumPieces(); i++ {
		qt.Check(t, qt.Equals(tt.pieces[i].relativeAvailability, int32(1)))
	}
	tt.dropConnection(c)
	tt.assertAllPiecesRelativeAvailabilityZero()
}
