package torrent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	g "github.com/anacrolix/generics"
	"github.com/anacrolix/missinggo/v2/filecache"
	"github.com/go-quicktest/qt"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	pp "github.com/anacrolix/torrent/peer_protocol"
	"github.com/anacrolix/torrent/storage"
	infohash_v2 "github.com/anacrolix/torrent/types/infohash-v2"
)

// Adds v2 info without piece layers, as from a magnet link, and returns a conn on it with the
// client locked.
func addV2InfoForHashRequests(t *testing.T, cfg *ClientConfig, opts AddTorrentOpts, infoBytes []byte) (*Torrent, *PeerConn) {
	cl, err := NewClient(cfg)
	qt.Assert(t, qt.IsNil(err))
	t.Cleanup(func() { cl.Close() })
	opts.InfoHashV2 = g.Some(infohash_v2.HashBytes(infoBytes))
	tt, _ := cl.AddTorrentOpt(opts)
	qt.Assert(t, qt.IsNil(tt.SetInfoBytes(infoBytes)))
	cl.lock()
	t.Cleanup(cl.unlock)
	c := cl.newConnection(nil, newConnectionOpts{network: "test"})
	c.setTorrent(tt)
	return tt, c
}

// A v2 piece hash we don't know must not be derived from data we wouldn't serve. Without piece
// layers the piece can't be checked, and storage holds whatever was already at the file's path.
func TestHashRequestDoesNotHashUnverifiedData(t *testing.T) {
	const pieceLength = 1 << 14
	cfg := TestingConfig(t)
	// Not part of the torrent, and not the length the torrent says, so completion is unknown.
	qt.Assert(t, qt.IsNil(os.WriteFile(
		filepath.Join(cfg.DataDir, "a"),
		[]byte(strings.Repeat("x", pieceLength)+"secret"),
		0o600,
	)))
	root := [32]byte{1}
	info := metainfo.Info{
		MetaVersion: 2,
		PieceLength: pieceLength,
		Name:        metainfo.NoName,
		FileTree: metainfo.FileTree{
			Dir: map[string]metainfo.FileTree{
				// Its second piece is 1 byte, so its hash gives that byte away.
				"a": {File: metainfo.FileTreeFile{Length: pieceLength + 1, PiecesRoot: string(root[:])}},
				// Keeps the torrent multi-file, so "a" is directly in the data dir.
				"b": {File: metainfo.FileTreeFile{Length: 1, PiecesRoot: strings.Repeat("b", 32)}},
			},
		},
	}
	tt, c := addV2InfoForHashRequests(t, cfg, AddTorrentOpts{}, bencode.MustMarshal(&info))
	qt.Assert(t, qt.IsFalse(tt.piece(1).Storage().Completion().Ok))
	_, err := c.getHashes(&pp.Message{PiecesRoot: root, Index: 0, Length: 2})
	qt.Check(t, qt.IsNotNil(err))
}

// Hash requests for pieces without a hash used to reach storage, which panicked when it wasn't
// open yet, or when it can't tell whether a piece without a hash is complete.
func TestHashRequestWithoutStorageCompletion(t *testing.T) {
	mi, err := metainfo.LoadFromFile("testdata/v2-multi-piece.torrent")
	qt.Assert(t, qt.IsNil(err))
	for _, tc := range []struct {
		name string
		opts func(t *testing.T) AddTorrentOpts
	}{
		{"DeferStorageOpen", func(t *testing.T) AddTorrentOpts {
			return AddTorrentOpts{DeferStorageOpen: true}
		}},
		{"ResourcePieces", func(t *testing.T) AddTorrentOpts {
			fc, err := filecache.NewCache(t.TempDir())
			qt.Assert(t, qt.IsNil(err))
			return AddTorrentOpts{Storage: storage.NewResourcePieces(fc.AsResourceProvider())}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := TestingConfig(t)
			tt, c := addV2InfoForHashRequests(t, cfg, tc.opts(t), mi.InfoBytes)
			f := tt.Files()[0]
			qt.Assert(t, qt.IsTrue(f.EndPieceIndex()-f.BeginPieceIndex() > 1))
			_, err := c.getHashes(&pp.Message{PiecesRoot: f.piecesRoot.Unwrap(), Index: 0, Length: 2})
			qt.Check(t, qt.IsNotNil(err))
		})
	}
}
