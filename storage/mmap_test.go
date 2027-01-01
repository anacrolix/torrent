package storage

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/go-quicktest/qt"

	"github.com/anacrolix/torrent/internal/testutil"
	"github.com/anacrolix/torrent/metainfo"
)

func TestMmapWindows(t *testing.T) {
	dir, mi := testutil.GreetingTestTorrent()
	cs := NewMMap(dir)
	defer func() {
		qt.Check(t, qt.IsNil(cs.Close()))
	}()
	info, err := mi.UnmarshalInfo()
	qt.Assert(t, qt.IsNil(err))
	ts, err := cs.OpenTorrent(context.Background(), &info, mi.HashInfoBytes())
	qt.Assert(t, qt.IsNil(err))
	defer func() {
		qt.Check(t, qt.IsNil(ts.Close()))
	}()
}

// On Windows, a torrent named after a drive ("C:") makes the joined name "C:..\..\..\escaped",
// whose first component isn't "..". Joined to the storage directory, "C:.." is an ordinary
// component, and the remaining ".." climb out of it.
func TestMmapVolumeNameTorrentNameEscape(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("volume names only exist on Windows")
	}
	parent := t.TempDir()
	dir := filepath.Join(parent, "storage")
	info := metainfo.Info{
		Name:        "C:",
		PieceLength: 1 << 14,
		Pieces:      make([]byte, 20),
		Files: []metainfo.FileInfo{
			{Path: []string{"..", "..", "..", "escaped"}, Length: 1},
		},
	}
	cs := NewMMapWithCompletion(dir, NewMapPieceCompletion())
	defer func() {
		qt.Check(t, qt.IsNil(cs.Close()))
	}()
	ts, err := cs.OpenTorrent(context.Background(), &info, metainfo.Hash{})
	if err == nil {
		qt.Check(t, qt.IsNil(ts.Close()))
	}
	qt.Check(t, qt.IsNotNil(err))
	_, err = os.Stat(filepath.Join(parent, "escaped"))
	qt.Check(t, qt.ErrorIs(err, fs.ErrNotExist))
}

// A torrent with an empty file has nothing mapped for it, and pieces still complete.
func TestMmapEmptyFile(t *testing.T) {
	info := &metainfo.Info{
		Name:        "t",
		PieceLength: 4,
		Pieces:      make([]byte, 20*4),
		Files: []metainfo.FileInfo{
			{Path: []string{"a"}, Length: 6},
			{Path: []string{"empty"}, Length: 0},
			{Path: []string{"b"}, Length: 10},
		},
	}
	s := NewMMap(t.TempDir())
	defer s.Close()
	tor, err := s.OpenTorrent(context.Background(), info, metainfo.Hash{})
	qt.Assert(t, qt.IsNil(err))
	defer tor.Close()
	data := []byte("abcdefghijklmnop")
	for i := range 4 {
		p := tor.Piece(info.Piece(i))
		_, err := p.WriteAt(data[i*4:i*4+4], 0)
		qt.Assert(t, qt.IsNil(err), qt.Commentf("piece %v", i))
		qt.Check(t, qt.IsNil(p.MarkComplete()), qt.Commentf("piece %v", i))
		b := make([]byte, 4)
		_, err = p.ReadAt(b, 0)
		qt.Check(t, qt.IsNil(err), qt.Commentf("piece %v", i))
		qt.Check(t, qt.Equals(string(b), string(data[i*4:i*4+4])))
	}
}
