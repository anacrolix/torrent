package torrent

import (
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/go-quicktest/qt"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// A hybrid torrent built from data on disk verifies complete against that data.
func TestHybridTorrentFromFilePathVerifies(t *testing.T) {
	const pieceLength = 1 << 16
	for _, sizes := range []map[string]int{
		{"": 2*pieceLength + 7},
		{"a": pieceLength + 1, "b/c": 0, "b/d": 3, "e": 3 * pieceLength},
	} {
		dir := t.TempDir()
		root := filepath.Join(dir, "data")
		for name, size := range sizes {
			path := filepath.Join(root, filepath.FromSlash(name))
			data := make([]byte, size)
			_, _ = rand.NewChaCha8([32]byte{byte(size)}).Read(data)
			qt.Assert(t, qt.IsNil(os.MkdirAll(filepath.Dir(path), 0o755)))
			qt.Assert(t, qt.IsNil(os.WriteFile(path, data, 0o644)))
		}
		info := metainfo.Info{PieceLength: pieceLength}
		pieceLayers, err := info.BuildHybridFromFilePath(root)
		qt.Assert(t, qt.IsNil(err))
		infoBytes, err := bencode.Marshal(&info)
		qt.Assert(t, qt.IsNil(err))
		mi := &metainfo.MetaInfo{InfoBytes: infoBytes, PieceLayers: pieceLayers}

		cfg := TestingConfig(t)
		cfg.DataDir = dir
		cfg.DefaultStorage = storage.NewFileOpts(storage.NewFileClientOpts{ClientBaseDir: dir})
		cl, err := NewClient(cfg)
		qt.Assert(t, qt.IsNil(err))
		tt, err := cl.AddTorrent(mi)
		qt.Assert(t, qt.IsNil(err))
		qt.Check(t, qt.IsTrue(tt.InfoHash() != (metainfo.Hash{})))
		qt.Check(t, qt.IsTrue(tt.infoHashV2.Ok))
		<-tt.GotInfo()
		qt.Assert(t, qt.IsNil(tt.VerifyData()))
		qt.Check(t, qt.Equals(tt.BytesCompleted(), tt.Length()))
		cl.Close()
	}
}

// A hybrid single-file torrent with a slashed name finds its data at the path v1 gives it.
func TestHybridSlashedSingleFileNameVerifies(t *testing.T) {
	const name = "idx/x.ef"
	dir := t.TempDir()
	path := filepath.Join(dir, filepath.FromSlash(name))
	data := make([]byte, 3<<16+5)
	_, _ = rand.NewChaCha8([32]byte{}).Read(data)
	qt.Assert(t, qt.IsNil(os.MkdirAll(filepath.Dir(path), 0o755)))
	qt.Assert(t, qt.IsNil(os.WriteFile(path, data, 0o644)))
	info := metainfo.Info{PieceLength: 1 << 16, Name: name, Length: int64(len(data))}
	pieceLayers, err := info.GenerateHybrid(func(metainfo.FileInfo) (io.ReadCloser, error) { return os.Open(path) })
	qt.Assert(t, qt.IsNil(err))
	infoBytes, err := bencode.Marshal(&info)
	qt.Assert(t, qt.IsNil(err))

	cfg := TestingConfig(t)
	cfg.DataDir = dir
	cfg.DefaultStorage = storage.NewFileOpts(storage.NewFileClientOpts{ClientBaseDir: dir})
	cl, err := NewClient(cfg)
	qt.Assert(t, qt.IsNil(err))
	defer cl.Close()
	tt, err := cl.AddTorrent(&metainfo.MetaInfo{InfoBytes: infoBytes, PieceLayers: pieceLayers})
	qt.Assert(t, qt.IsNil(err))
	<-tt.GotInfo()
	qt.Assert(t, qt.IsTrue(tt.Info().HasV2()))
	qt.Assert(t, qt.IsNil(tt.VerifyData()))
	qt.Check(t, qt.Equals(tt.BytesCompleted(), tt.Length()))
}
