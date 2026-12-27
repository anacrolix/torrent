package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/anacrolix/missinggo/v2"
	"github.com/go-quicktest/qt"

	"github.com/anacrolix/torrent/metainfo"
)

func TestShortFile(t *testing.T) {
	td := t.TempDir()
	s := NewFile(td)
	defer s.Close()
	info := &metainfo.Info{
		Name:        "a",
		Length:      2,
		PieceLength: missinggo.MiB,
		Pieces:      make([]byte, 20),
	}
	ts, err := s.OpenTorrent(context.Background(), info, metainfo.Hash{})
	qt.Assert(t, qt.IsNil(err))
	defer ts.Close()
	f, err := os.Create(filepath.Join(td, "a"))
	qt.Assert(t, qt.IsNil(err))
	err = f.Truncate(1)
	qt.Assert(t, qt.IsNil(err))
	f.Close()
	var buf bytes.Buffer
	p := info.Piece(0)
	n, err := io.Copy(&buf, io.NewSectionReader(ts.Piece(p), 0, p.Length()))
	qt.Check(t, qt.Equals(n, int64(1)))
	switch err {
	case nil, io.EOF:
	default:
		t.Fatalf("unexpected error: %v", err)
	}
}

// The memory mapped implementation faults when a mapped file is replaced or
// truncated by something else, so clients that share their files with another
// writer need a way to ask for the classic one.
func TestDisableMmapSelectsTheClassicFileIo(t *testing.T) {
	if _, ok := (NewFileClientOpts{DisableMmap: true}).fileIo().(*classicFileIo); !ok {
		t.Fatalf("DisableMmap gives %T, want the classic file io", (NewFileClientOpts{DisableMmap: true}).fileIo())
	}
	def := NewFileClientOpts{}.fileIo()
	if _, ok := def.(*classicFileIo); ok != (os.Getenv("TORRENT_STORAGE_DEFAULT_FILE_IO") == "classic") {
		t.Fatalf("default file io is %T, which does not follow TORRENT_STORAGE_DEFAULT_FILE_IO=%q",
			def, os.Getenv("TORRENT_STORAGE_DEFAULT_FILE_IO"))
	}
}

// Pieces spanning an empty file in the middle of a torrent are written and read like any other.
func TestPiecesSpanningEmptyFile(t *testing.T) {
	for _, disableMmap := range []bool{false, true} {
		t.Run(fmt.Sprintf("DisableMmap=%v", disableMmap), func(t *testing.T) {
			dir := t.TempDir()
			info, tor := openEmptyFileTorrent(t, NewFileClientOpts{
				ClientBaseDir:   dir,
				PieceCompletion: NewMapPieceCompletion(),
				DisableMmap:     disableMmap,
			})
			defer tor.Close()
			data := []byte("abcdefghijklmnop")
			for i := range 4 {
				p := tor.Piece(info.Piece(i))
				_, err := p.WriteAt(data[i*4:i*4+4], 0)
				qt.Assert(t, qt.IsNil(err), qt.Commentf("piece %v", i))
				qt.Assert(t, qt.IsNil(p.MarkComplete()))
			}
			for i := range 4 {
				p := tor.Piece(info.Piece(i))
				b := make([]byte, 4)
				_, err := p.ReadAt(b, 0)
				qt.Check(t, qt.IsNil(err), qt.Commentf("piece %v", i))
				qt.Check(t, qt.Equals(string(b), string(data[i*4:i*4+4])))
				var buf bytes.Buffer
				_, err = p.(io.WriterTo).WriteTo(&buf)
				qt.Check(t, qt.IsNil(err))
				qt.Check(t, qt.Equals(buf.String(), string(data[i*4:i*4+4])))
			}
			// The empty file is there, and no part file was made for it.
			fi, err := os.Stat(filepath.Join(dir, "t", "empty"))
			qt.Assert(t, qt.IsNil(err))
			qt.Check(t, qt.Equals(fi.Size(), int64(0)))
			_, err = os.Stat(filepath.Join(dir, "t", "empty.part"))
			qt.Check(t, qt.ErrorIs(err, os.ErrNotExist))
		})
	}
}

// Opens storage for a torrent with an empty file between two others.
func openEmptyFileTorrent(t *testing.T, opts NewFileClientOpts) (*metainfo.Info, TorrentImpl) {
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
	s := NewFileOpts(opts)
	t.Cleanup(func() { s.Close() })
	tor, err := s.OpenTorrent(context.Background(), info, metainfo.Hash{})
	qt.Assert(t, qt.IsNil(err))
	return info, tor
}

// Flushing a piece that spans an empty file syncs the files around it. The empty file has no part
// file to sync.
func TestFlushPieceSpanningEmptyFile(t *testing.T) {
	for _, disableMmap := range []bool{false, true} {
		t.Run(fmt.Sprintf("DisableMmap=%v", disableMmap), func(t *testing.T) {
			info, tor := openEmptyFileTorrent(t, NewFileClientOpts{
				ClientBaseDir:   t.TempDir(),
				PieceCompletion: NewMapPieceCompletion(),
				DisableMmap:     disableMmap,
			})
			defer tor.Close()
			p := tor.Piece(info.Piece(1))
			_, err := p.WriteAt([]byte("efgh"), 0)
			qt.Assert(t, qt.IsNil(err))
			qt.Check(t, qt.IsNil(p.(*filePieceImpl).Flush()))
		})
	}
}

// A piece that spans an empty file and fails its hash leaves the empty file alone, so the torrent
// still completes after a restart, and every file gets its final name.
func TestRestartAfterBadPieceSpanningEmptyFile(t *testing.T) {
	for _, disableMmap := range []bool{false, true} {
		t.Run(fmt.Sprintf("DisableMmap=%v", disableMmap), func(t *testing.T) {
			dir := t.TempDir()
			opts := NewFileClientOpts{
				ClientBaseDir:   dir,
				PieceCompletion: NewMapPieceCompletion(),
				DisableMmap:     disableMmap,
			}
			info, tor := openEmptyFileTorrent(t, opts)
			p := tor.Piece(info.Piece(1))
			_, err := p.WriteAt([]byte("XXXX"), 0)
			qt.Assert(t, qt.IsNil(err))
			qt.Assert(t, qt.IsNil(p.MarkNotComplete()))
			qt.Assert(t, qt.IsNil(tor.Close()))
			info, tor = openEmptyFileTorrent(t, opts)
			defer tor.Close()
			data := []byte("abcdefghijklmnop")
			// The piece spanning the empty file comes last, so it's the one that completes a and b.
			for _, i := range []int{0, 2, 3, 1} {
				p := tor.Piece(info.Piece(i))
				_, err := p.WriteAt(data[i*4:i*4+4], 0)
				qt.Assert(t, qt.IsNil(err), qt.Commentf("piece %v", i))
				qt.Assert(t, qt.IsNil(p.MarkComplete()), qt.Commentf("piece %v", i))
			}
			for _, name := range []string{"a", "empty", "b"} {
				_, err := os.Stat(filepath.Join(dir, "t", name))
				qt.Check(t, qt.IsNil(err), qt.Commentf("%v", name))
				_, err = os.Stat(filepath.Join(dir, "t", name+".part"))
				qt.Check(t, qt.ErrorIs(err, os.ErrNotExist), qt.Commentf("%v.part", name))
			}
		})
	}
}

// A piece that spans an empty file stays complete when the empty file goes missing: none of the
// piece is stored in it.
func TestCompletionOfPieceSpanningMissingEmptyFile(t *testing.T) {
	dir := t.TempDir()
	info, tor := openEmptyFileTorrent(t, NewFileClientOpts{
		ClientBaseDir:   dir,
		PieceCompletion: NewMapPieceCompletion(),
	})
	defer tor.Close()
	p := tor.Piece(info.Piece(1))
	_, err := p.WriteAt([]byte("efgh"), 0)
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.IsNil(p.MarkComplete()))
	qt.Assert(t, qt.IsNil(os.Remove(filepath.Join(dir, "t", "empty"))))
	qt.Check(t, qt.Equals(p.Completion(), Completion{Complete: true, Ok: true}))
}

// Data that something else left in the empty file says nothing about the piece that spans it: the
// piece is still complete when the torrent is opened again.
func TestOpenWithDataInEmptyFile(t *testing.T) {
	dir := t.TempDir()
	open := func() (*metainfo.Info, TorrentImpl) {
		return openEmptyFileTorrent(t, NewFileClientOpts{
			ClientBaseDir:   dir,
			PieceCompletion: NewMapPieceCompletion(),
		})
	}
	info, tor := open()
	data := []byte("abcdefghijklmnop")
	for i := range 4 {
		p := tor.Piece(info.Piece(i))
		_, err := p.WriteAt(data[i*4:i*4+4], 0)
		qt.Assert(t, qt.IsNil(err), qt.Commentf("piece %v", i))
		qt.Assert(t, qt.IsNil(p.MarkComplete()), qt.Commentf("piece %v", i))
	}
	qt.Assert(t, qt.IsNil(tor.Close()))
	qt.Assert(t, qt.IsNil(os.WriteFile(filepath.Join(dir, "t", "empty"), []byte("x"), 0o644)))
	info, tor = open()
	defer tor.Close()
	for i := range 4 {
		qt.Check(t, qt.Equals(tor.Piece(info.Piece(i)).Completion(), Completion{Complete: true, Ok: true}), qt.Commentf("piece %v", i))
	}
}

// Records the files flushed, and fails the flush of those named in fail without flushing them.
type flushRecorder struct {
	fileIo
	flushed []string
	fail    map[string]error
}

func (me *flushRecorder) flush(name string, offset, nbytes int64) error {
	base := filepath.Base(name)
	me.flushed = append(me.flushed, base)
	if err := me.fail[base]; err != nil {
		return err
	}
	return me.fileIo.flush(name, offset, nbytes)
}

// Flushing a piece flushes every file it's in. A file that fails doesn't stop the ones after it, and
// neither does a complete file, which has its final name and no part file left.
func TestFlushPieceInFailingAndCompleteFiles(t *testing.T) {
	for _, disableMmap := range []bool{false, true} {
		t.Run(fmt.Sprintf("DisableMmap=%v", disableMmap), func(t *testing.T) {
			info := &metainfo.Info{
				Name:        "t",
				PieceLength: 4,
				Pieces:      make([]byte, 20*4),
				Files: []metainfo.FileInfo{
					{Path: []string{"a"}, Length: 6},
					{Path: []string{"b"}, Length: 10},
				},
			}
			dir := t.TempDir()
			var logs bytes.Buffer
			s := NewFileOpts(NewFileClientOpts{
				ClientBaseDir:   dir,
				PieceCompletion: NewMapPieceCompletion(),
				DisableMmap:     disableMmap,
				Logger:          slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})),
			})
			defer s.Close()
			tor, err := s.OpenTorrent(context.Background(), info, metainfo.Hash{})
			qt.Assert(t, qt.IsNil(err))
			defer tor.Close()
			// Piece 1 is in both files.
			p := tor.Piece(info.Piece(1)).(*filePieceImpl)
			failed := errors.New("flush failed")
			rec := &flushRecorder{fileIo: p.t.io, fail: map[string]error{"a.part": failed}}
			p.t.io = rec
			_, err = p.WriteAt([]byte("efgh"), 0)
			qt.Assert(t, qt.IsNil(err))
			qt.Check(t, qt.ErrorIs(p.Flush(), failed))
			qt.Check(t, qt.DeepEquals(rec.flushed, []string{"a.part", "b.part"}))

			rec.fail = nil
			rec.flushed = nil
			_, err = tor.Piece(info.Piece(0)).WriteAt([]byte("abcd"), 0)
			qt.Assert(t, qt.IsNil(err))
			qt.Assert(t, qt.IsNil(tor.Piece(info.Piece(0)).MarkComplete()))
			qt.Assert(t, qt.IsNil(p.MarkComplete()))
			// The complete file is flushed before it gets its final name.
			qt.Check(t, qt.DeepEquals(rec.flushed, []string{"a.part"}))
			_, err = os.Stat(filepath.Join(dir, "t", "a.part"))
			qt.Assert(t, qt.ErrorIs(err, os.ErrNotExist))
			rec.flushed = nil
			qt.Check(t, qt.IsNil(p.Flush()))
			qt.Check(t, qt.DeepEquals(rec.flushed, []string{"a.part", "b.part"}))
			// Promoting the complete file again, as a second piece completing at the same time does,
			// finds nothing to do.
			qt.Check(t, qt.IsNil(p.promotePartFile(p.t.file(0))))
			qt.Check(t, qt.Equals(logs.String(), ""))
		})
	}
}

// A file that grows after its pieces are complete leaves the piece holding its end incomplete.
func TestCompletionOfFileGrownAfterComplete(t *testing.T) {
	info := &metainfo.Info{
		Name:        "a",
		Length:      6,
		PieceLength: 4,
		Pieces:      make([]byte, 20*2),
	}
	dir := t.TempDir()
	s := NewFileOpts(NewFileClientOpts{
		ClientBaseDir:   dir,
		PieceCompletion: NewMapPieceCompletion(),
	})
	defer s.Close()
	tor, err := s.OpenTorrent(context.Background(), info, metainfo.Hash{})
	qt.Assert(t, qt.IsNil(err))
	defer tor.Close()
	data := []byte("abcdef")
	for i := range 2 {
		p := info.Piece(i)
		ps := tor.Piece(p)
		_, err := ps.WriteAt(data[p.Offset():p.Offset()+p.Length()], 0)
		qt.Assert(t, qt.IsNil(err))
		qt.Assert(t, qt.IsNil(ps.MarkComplete()))
	}
	path := filepath.Join(dir, "a")
	// Completed files are made read-only.
	qt.Assert(t, qt.IsNil(os.Chmod(path, 0o644)))
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	qt.Assert(t, qt.IsNil(err))
	_, err = f.Write([]byte{0})
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.IsNil(f.Close()))
	qt.Check(t, qt.IsTrue(tor.Piece(info.Piece(0)).Completion().Complete))
	c := tor.Piece(info.Piece(1)).Completion()
	qt.Check(t, qt.IsTrue(c.Ok))
	qt.Check(t, qt.IsFalse(c.Complete))
}

// A file can grow while a writer for it is cached, and a cached writer isn't truncated when it's
// reused. MarkComplete must still not complete the piece holding the end of the file.
func TestMarkCompleteFileGrownWithCachedWriter(t *testing.T) {
	for _, disableMmap := range []bool{false, true} {
		t.Run(fmt.Sprintf("DisableMmap=%v", disableMmap), func(t *testing.T) {
			info := &metainfo.Info{
				Name:        "a",
				Length:      6,
				PieceLength: 4,
				Pieces:      make([]byte, 20*2),
			}
			dir := t.TempDir()
			s := NewFileOpts(NewFileClientOpts{
				ClientBaseDir:   dir,
				PieceCompletion: NewMapPieceCompletion(),
				DisableMmap:     disableMmap,
			})
			defer s.Close()
			tor, err := s.OpenTorrent(context.Background(), info, metainfo.Hash{})
			qt.Assert(t, qt.IsNil(err))
			defer tor.Close()
			data := []byte("abcdef")
			for i := range 2 {
				p := info.Piece(i)
				_, err := tor.Piece(p).WriteAt(data[p.Offset():p.Offset()+p.Length()], 0)
				qt.Assert(t, qt.IsNil(err))
			}
			// The data is in a part file until the file is complete.
			path := filepath.Join(dir, "a.part")
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
			qt.Assert(t, qt.IsNil(err))
			_, err = f.Write([]byte{0})
			qt.Assert(t, qt.IsNil(err))
			qt.Assert(t, qt.IsNil(f.Close()))
			last := tor.Piece(info.Piece(1))
			if last.MarkComplete() == nil {
				// Piece 0 isn't complete, so the file is still the part file.
				fi, err := os.Stat(path)
				qt.Assert(t, qt.IsNil(err))
				qt.Check(t, qt.Equals(fi.Size(), int64(6)))
				qt.Check(t, qt.IsTrue(last.Completion().Complete))
			}
		})
	}
}
