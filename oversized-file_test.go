package torrent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	g "github.com/anacrolix/generics"
	qt "github.com/go-quicktest/qt"

	"github.com/anacrolix/torrent/internal/testutil"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// Bytes past the end of a file aren't covered by any piece hash, so the file storage trims them
// once the piece holding the end of the file passes its hash. With part files, the file must stay
// at its final path rather than be moved back to a part file.
func TestVerifyDataTrimsOversizedFile(t *testing.T) {
	mi, err := metainfo.LoadFromFile("testdata/v2-multi-piece.torrent")
	qt.Assert(t, qt.IsNil(err))
	data, err := os.ReadFile("testdata/v2-multi-piece/data.bin")
	qt.Assert(t, qt.IsNil(err))
	for _, opts := range []storage.NewFileClientOpts{
		{},
		{DisableMmap: true},
		{UsePartFiles: g.Some(true)},
		{DisableMmap: true, UsePartFiles: g.Some(true)},
	} {
		t.Run(fmt.Sprintf("DisableMmap=%v,UsePartFiles=%v", opts.DisableMmap, opts.UsePartFiles.Value), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "data.bin")
			qt.Assert(t, qt.IsNil(os.WriteFile(path, append(data, 0), 0o644)))
			cfg := TestingConfig(t)
			opts.ClientBaseDir = dir
			cfg.DefaultStorage = storage.NewFileOpts(opts)
			cl, err := NewClient(cfg)
			qt.Assert(t, qt.IsNil(err))
			defer cl.Close()
			tt, err := cl.AddTorrent(mi)
			qt.Assert(t, qt.IsNil(err))
			<-tt.GotInfo()
			qt.Assert(t, qt.IsNil(tt.VerifyDataContext(t.Context())))
			qt.Check(t, qt.IsTrue(tt.Complete().Bool()))
			got, err := os.ReadFile(path)
			qt.Assert(t, qt.IsNil(err))
			qt.Check(t, qt.Equals(len(got), len(data)))
		})
	}
}

// Downloading the piece that holds the end of an oversized file trims the file to its torrent length.
// The data is wrong, so verifying can't complete the piece and trim it first.
func TestDownloadTrimsOversizedFile(t *testing.T) {
	for _, disableMmap := range []bool{false, true} {
		t.Run(fmt.Sprintf("DisableMmap=%v", disableMmap), func(t *testing.T) {
			seederDataDir, mi := testutil.GreetingTestTorrent()
			defer os.RemoveAll(seederDataDir)
			cfg := TestingConfig(t)
			cfg.Seed = true
			cfg.DataDir = seederDataDir
			seeder, err := NewClient(cfg)
			qt.Assert(t, qt.IsNil(err))
			defer seeder.Close()
			seederTorrent, err := seeder.AddTorrent(mi)
			qt.Assert(t, qt.IsNil(err))
			qt.Assert(t, qt.IsNil(seederTorrent.VerifyDataContext(t.Context())))
			qt.Assert(t, qt.IsTrue(seederTorrent.Complete().Bool()))

			leecherDataDir := t.TempDir()
			path := filepath.Join(leecherDataDir, testutil.GreetingFileName)
			qt.Assert(t, qt.IsNil(os.WriteFile(path, []byte(strings.Repeat("x", len(testutil.GreetingFileContents))+"extra"), 0o644)))
			cfg = TestingConfig(t)
			cfg.DefaultStorage = storage.NewFileOpts(storage.NewFileClientOpts{
				ClientBaseDir: leecherDataDir,
				DisableMmap:   disableMmap,
			})
			leecher, err := NewClient(cfg)
			qt.Assert(t, qt.IsNil(err))
			defer leecher.Close()
			leecherTorrent, err := leecher.AddTorrent(mi)
			qt.Assert(t, qt.IsNil(err))
			<-leecherTorrent.GotInfo()
			qt.Assert(t, qt.IsNil(leecherTorrent.VerifyDataContext(t.Context())))
			qt.Assert(t, qt.IsFalse(leecherTorrent.Complete().Bool()))
			leecherTorrent.AddClientPeer(seeder)
			leecherTorrent.DownloadAll()
			<-leecherTorrent.Complete().On()
			got, err := os.ReadFile(path)
			qt.Assert(t, qt.IsNil(err))
			qt.Check(t, qt.Equals(string(got), testutil.GreetingFileContents))
		})
	}
}
