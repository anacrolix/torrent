package storage

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	g "github.com/anacrolix/generics"
	"github.com/go-quicktest/qt"

	"github.com/anacrolix/torrent/metainfo"
)

// The path-based storages, as a torrent's files are laid out under dir.
var pathStorages = []struct {
	name string
	new  func(dir string) ClientImplCloser
}{
	{"FilePartFiles", func(dir string) ClientImplCloser {
		return NewFileOpts(NewFileClientOpts{ClientBaseDir: dir, UsePartFiles: g.Some(true)})
	}},
	{"FileNoPartFiles", func(dir string) ClientImplCloser {
		return NewFileOpts(NewFileClientOpts{ClientBaseDir: dir, UsePartFiles: g.Some(false)})
	}},
	{"MMap", func(dir string) ClientImplCloser {
		return NewMMapWithCompletion(dir, NewMapPieceCompletion())
	}},
}

func openPathStorageForTest(t *testing.T, newStorage func(string) ClientImplCloser, dir string, info *metainfo.Info) (TorrentImpl, error) {
	t.Helper()
	cl := newStorage(dir)
	t.Cleanup(func() { cl.Close() })
	ts, err := cl.OpenTorrent(context.Background(), info, metainfo.Hash{})
	if err == nil {
		t.Cleanup(func() { ts.Close() })
	}
	return ts, err
}

// Distinct paths of a torrent that are one file on disk are refused, as paths that are the same
// string are. Otherwise a torrent could list a file that's already there under many names, and the
// initial check would test its bytes against a different guess for each of them.
func TestOpenTorrentRejectsFilesThatAreTheSameOnDisk(t *testing.T) {
	for _, tc := range []struct {
		name string
		// Makes a second name for t/a, or skips the test.
		alias func(t *testing.T, dir string) string
	}{
		{"HardLink", func(t *testing.T, dir string) string {
			err := os.Link(filepath.Join(dir, "t", "a"), filepath.Join(dir, "t", "b"))
			if err != nil {
				t.Skipf("can't create hard link: %v", err)
			}
			return "b"
		}},
		{"Symlink", func(t *testing.T, dir string) string {
			symlinkOrSkip(t, "a", filepath.Join(dir, "t", "b"))
			return "b"
		}},
		{"CaseInsensitive", func(t *testing.T, dir string) string {
			if _, err := os.Stat(filepath.Join(dir, "t", "A")); err != nil {
				t.Skip("file system is case-sensitive")
			}
			return "A"
		}},
	} {
		for _, s := range pathStorages {
			t.Run(tc.name+"/"+s.name, func(t *testing.T) {
				dir := t.TempDir()
				existing := filepath.Join(dir, "t", "a")
				writeTestFile(t, existing, "secret")
				alias := tc.alias(t, dir)
				info := multiFileInfo(
					metainfo.FileInfo{Path: []string{"a"}, Length: 6},
					metainfo.FileInfo{Path: []string{alias}, Length: 6},
				)
				_, err := openPathStorageForTest(t, s.new, dir, info)
				qt.Assert(t, qt.ErrorMatches(err, `file 1: .* is the same file as file 0`))
				assertFileContents(t, existing, "secret")
			})
		}
	}
}

// Padding files aren't stored: they read as zeroes and writes to them are dropped, whatever is at
// their path. Padding files of the same length may share a path, so storing them would let the data
// of one replace another's, and reading them would let a torrent test guesses against a file it
// names as padding as many times as it likes.
func TestPaddingFilesReadAsZeroes(t *testing.T) {
	for _, s := range pathStorages {
		t.Run(s.name, func(t *testing.T) {
			dir := t.TempDir()
			existing := filepath.Join(dir, "t", "secret")
			writeTestFile(t, existing, "ab")
			pad := metainfo.FileInfo{Path: []string{"secret"}, Length: 2, ExtendedFileAttrs: metainfo.ExtendedFileAttrs{Attr: "p"}}
			info := multiFileInfo(
				metainfo.FileInfo{Path: []string{"a"}, Length: 2},
				pad,
				metainfo.FileInfo{Path: []string{"b"}, Length: 2},
				pad,
			)
			ts, err := openPathStorageForTest(t, s.new, dir, info)
			qt.Assert(t, qt.IsNil(err))
			for i := range info.NumPieces() {
				p := ts.Piece(info.Piece(i))
				b := make([]byte, 4)
				_, err = p.ReadAt(b, 0)
				if err != nil {
					qt.Assert(t, qt.ErrorIs(err, io.EOF))
				}
				qt.Check(t, qt.DeepEquals(b[2:], []byte{0, 0}), qt.Commentf("piece %v before writing", i))
				data := []byte{byte('a' + i), byte('a' + i), 'x', 'y'}
				_, err = p.WriteAt(data, 0)
				qt.Assert(t, qt.IsNil(err))
				qt.Assert(t, qt.IsNil(p.MarkComplete()))
				_, err = p.ReadAt(b, 0)
				qt.Assert(t, qt.IsNil(err))
				qt.Check(t, qt.DeepEquals(b, []byte{byte('a' + i), byte('a' + i), 0, 0}), qt.Commentf("piece %v", i))
				if wt, ok := p.(io.WriterTo); ok {
					var buf bytes.Buffer
					_, err = wt.WriteTo(&buf)
					qt.Assert(t, qt.IsNil(err))
					qt.Check(t, qt.DeepEquals(buf.Bytes(), b), qt.Commentf("piece %v", i))
				}
			}
			assertFileContents(t, existing, "ab")
		})
	}
}

// With part files, pieces of files that are all there are taken as complete without hashing. That
// says nothing about a piece that is all padding, since padding isn't stored: it's left to be hashed.
func TestPaddingOnlyPieceNotCompleteFromFileNames(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "t", "a"), "data")
	info := multiFileInfo(
		metainfo.FileInfo{Path: []string{"pad"}, Length: 4, ExtendedFileAttrs: metainfo.ExtendedFileAttrs{Attr: "p"}},
		metainfo.FileInfo{Path: []string{"a"}, Length: 4},
	)
	ts, err := openFileStorageForTest(t, dir, info, true)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.IsFalse(ts.Piece(info.Piece(0)).Completion().Complete))
	qt.Check(t, qt.IsTrue(ts.Piece(info.Piece(1)).Completion().Complete))
}
