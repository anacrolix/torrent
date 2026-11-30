package storage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-quicktest/qt"

	"github.com/anacrolix/torrent/metainfo"
)

const reservedForPieceCompletionErr = `.* is reserved for piece completion`

// A torrent mustn't be able to put its files where the piece completion databases for the client
// base directory are kept: whoever writes them decides which pieces are complete.
func TestPieceCompletionFilePathsReserved(t *testing.T) {
	files := func(paths ...string) (ret []metainfo.FileInfo) {
		for _, p := range paths {
			ret = append(ret, metainfo.FileInfo{Path: []string{p}})
		}
		return
	}
	cases := []struct {
		info     metainfo.Info
		reserved bool
	}{
		{info: metainfo.Info{Name: ".torrent.db"}, reserved: true},
		{info: metainfo.Info{Name: ".torrent.bolt.db"}, reserved: true},
		{info: metainfo.Info{Name: ".torrent.db.part"}, reserved: true},
		{info: metainfo.Info{Name: ".torrent.db-shm.part"}, reserved: true},
		{info: metainfo.Info{Name: ".Torrent.DB-wal", Files: files("a")}, reserved: true},
		{info: metainfo.Info{Name: "a", Files: []metainfo.FileInfo{{Path: []string{"..", ".torrent.db-journal"}}}}, reserved: true},
		{info: metainfo.Info{Name: ".", Files: files(".torrent.db", ".torrent.db-shm")}, reserved: true},
		// The same names in a torrent's own directory are fine.
		{info: metainfo.Info{Name: "a", Files: files(".torrent.db")}},
		{info: metainfo.Info{Name: "torrent.db"}},
		{info: metainfo.Info{Name: "a.torrent.db"}},
	}
	clients := map[string]func(baseDir string) ClientImplCloser{
		"File": func(baseDir string) ClientImplCloser {
			return NewFileOpts(NewFileClientOpts{ClientBaseDir: baseDir})
		},
		"FileByInfoHash": func(baseDir string) ClientImplCloser {
			return NewFileOpts(NewFileClientOpts{ClientBaseDir: baseDir, TorrentDirMaker: infoHashPathMaker})
		},
		"MMap": func(baseDir string) ClientImplCloser {
			return NewMMapWithCompletion(baseDir, NewMapPieceCompletion())
		},
	}
	for clientName, newClient := range clients {
		for i, _case := range cases {
			t.Run(fmt.Sprintf("%v/Case%v", clientName, i), func(t *testing.T) {
				_case.info.PieceLength = 1 << 14
				client := newClient(t.TempDir())
				defer func() { qt.Assert(t, qt.IsNil(client.Close())) }()
				torImpl, err := client.OpenTorrent(context.Background(), &_case.info, metainfo.Hash{})
				// Every torrent is in its own directory when they're laid out by infohash.
				if _case.reserved && clientName != "FileByInfoHash" {
					qt.Check(t, qt.ErrorMatches(err, reservedForPieceCompletionErr))
				} else {
					qt.Assert(t, qt.IsNil(err))
					qt.Check(t, qt.IsNil(torImpl.Close()))
				}
			})
		}
	}
}

// The default storages keep their database in the base directory, where a multi-file torrent puts
// its files when its name is left out (file storage) or resolves to nothing (mmap storage). Opening
// such a torrent mustn't touch the database.
func TestDefaultPieceCompletionNotOpenedAsTorrentFile(t *testing.T) {
	for _, storageName := range []string{"File", "MMap"} {
		t.Run(storageName, func(t *testing.T) {
			baseDir := t.TempDir()
			var client ClientImplCloser
			var name string
			switch storageName {
			case "File":
				client = NewFile(baseDir)
				name = metainfo.NoName
			case "MMap":
				client = NewMMap(baseDir)
				name = "."
			}
			defer func() { qt.Assert(t, qt.IsNil(client.Close())) }()
			dbPath := findDefaultPieceCompletionDb(t, baseDir)
			before, err := os.ReadFile(dbPath)
			qt.Assert(t, qt.IsNil(err))
			info := metainfo.Info{
				Name:        name,
				PieceLength: 1 << 14,
				Files: []metainfo.FileInfo{
					{Path: []string{filepath.Base(dbPath)}, Length: int64(len(before)) + 1},
				},
			}
			_, err = client.OpenTorrent(context.Background(), &info, metainfo.Hash{})
			qt.Check(t, qt.ErrorMatches(err, reservedForPieceCompletionErr))
			after, err := os.ReadFile(dbPath)
			qt.Assert(t, qt.IsNil(err))
			qt.Check(t, qt.DeepEquals(after, before))
		})
	}
}

// Some filesystems have other names for a file than the one it was created with, such as 8.3 short
// names on FAT and NTFS. A hard link stands in for one here.
func TestPieceCompletionDbAliasReserved(t *testing.T) {
	baseDir := t.TempDir()
	client := NewFile(baseDir)
	defer func() { qt.Assert(t, qt.IsNil(client.Close())) }()
	dbPath := findDefaultPieceCompletionDb(t, baseDir)
	const alias = "TORREN~1.DB"
	err := os.Link(dbPath, filepath.Join(baseDir, alias))
	if err != nil {
		t.Skipf("can't make hard link: %v", err)
	}
	info := metainfo.Info{Name: alias, PieceLength: 1 << 14, Length: 1 << 14, Pieces: make([]byte, 20)}
	_, err = client.OpenTorrent(context.Background(), &info, metainfo.Hash{})
	qt.Check(t, qt.ErrorMatches(err, reservedForPieceCompletionErr))
}

// Returns the path of the default piece completion database in dir, skipping the test if this build
// doesn't have one.
func findDefaultPieceCompletionDb(t *testing.T, dir string) string {
	for _, name := range []string{sqlitePieceCompletionFileName, boltPieceCompletionFileName} {
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	t.Skip("no default piece completion database in this build")
	panic("unreachable")
}
