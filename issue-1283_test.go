package torrent

import (
	"bufio"
	"net"
	"testing"
	"time"

	qt "github.com/go-quicktest/qt"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	pp "github.com/anacrolix/torrent/peer_protocol"
)

// A peer with the fast extension answers each of our cancels with a Reject (BEP 6). Those acks
// must not stop the connection from requesting again, as a Reject that refuses a request does.
// https://github.com/anacrolix/torrent/issues/1283
func TestIssue1283RequestsResumeAfterCancelAcks(t *testing.T) {
	const pieceLength = 1 << 20
	info := metainfo.Info{
		Name:        "issue1283",
		Length:      pieceLength,
		PieceLength: pieceLength,
		Pieces:      make([]byte, metainfo.HashSize),
	}
	infoBytes, err := bencode.Marshal(info)
	qt.Assert(t, qt.IsNil(err))
	mi := &metainfo.MetaInfo{InfoBytes: infoBytes}

	l, err := net.Listen("tcp4", "127.0.0.1:0")
	qt.Assert(t, qt.IsNil(err))
	t.Cleanup(func() { l.Close() })

	cfg := TestingConfig(t)
	cfg.DisableUTP = true
	cfg.DisableIPv6 = true
	cfg.HeaderObfuscationPolicy = HeaderObfuscationPolicy{Preferred: false, RequirePreferred: true}
	cl, err := NewClient(cfg)
	qt.Assert(t, qt.IsNil(err))
	t.Cleanup(func() { cl.Close() })
	tor, err := cl.AddTorrent(mi)
	qt.Assert(t, qt.IsNil(err))
	<-tor.GotInfo()
	tor.Piece(0).SetPriority(PiecePriorityNormal)

	// A seeder that has everything, unchokes, and never sends data.
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		ih := mi.HashInfoBytes()
		_, err = pp.Handshake(t.Context(), conn, &ih, [20]byte{1},
			pp.NewPeerExtensionBytes(pp.ExtensionBitFast))
		if err != nil {
			conn.Close()
			return
		}
		accepted <- conn
	}()
	tor.AddPeers([]PeerInfo{{Addr: l.Addr(), Trusted: true}})
	var conn net.Conn
	select {
	case conn = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("the client did not connect")
	}
	t.Cleanup(func() { conn.Close() })
	requests := make(chan pp.Message, 1024)
	go func() {
		d := pp.Decoder{R: bufio.NewReader(conn), MaxLength: 1 << 20}
		for {
			var m pp.Message
			if d.Decode(&m) != nil {
				return
			}
			if m.Type == pp.Request {
				requests <- m
			}
		}
	}()
	send := func(m pp.Message) {
		_, err := conn.Write(m.MustMarshalBinary())
		qt.Assert(t, qt.IsNil(err))
	}
	// Requests received until none arrives for a while.
	collect := func() (ret []pp.Message) {
		for {
			select {
			case m := <-requests:
				ret = append(ret, m)
			case <-time.After(time.Second):
				return
			}
		}
	}
	send(pp.Message{Type: pp.HaveAll})
	send(pp.Message{Type: pp.Unchoke})
	sent := collect()
	qt.Assert(t, qt.IsTrue(len(sent) > 0))

	// Cancel everything in flight, as when the piece is completed through another peer.
	cl.lock()
	tor.cancelRequestsForPiece(0)
	cl.unlock()
	for _, r := range sent {
		send(pp.Message{Type: pp.Reject, Index: r.Index, Begin: r.Begin, Length: r.Length})
	}
	qt.Check(t, qt.IsTrue(len(collect()) > 0),
		qt.Commentf("no requests after the cancels were acknowledged"))
}
