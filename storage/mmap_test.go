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
