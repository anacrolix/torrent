package storage

import (
	"bytes"
	"context"
	"errors"
	"expvar"
	"io"
	"os"
	"path/filepath"
	"testing"

	g "github.com/anacrolix/generics"
	"github.com/go-quicktest/qt"

	"github.com/anacrolix/torrent/metainfo"
)

func seekDataCount(key string) int64 {
	if v, ok := packageExpvarMap.Get(key).(*expvar.Int); ok {
		return v.Value()
	}
	return 0
}

type seekDataCase struct {
	name string
	// writes are done through the storage (so its writer is open) before the hash of piece 0;
	// onDisk, when not nil, is the file written behind the storage instead.
	writes func(t *testing.T, p0, p1 PieceImpl)
	onDisk []byte
}

const seekDataPiece = 1 << 14

// hashPiece0 hashes piece 0, as a piece check does, of a torrent of one file of two pieces,
// after the case's writes, with the option given. It returns what was read, the error and how many
// SEEK_DATA went through the writer handle and through a handle of its own.
func hashPiece0(t *testing.T, c seekDataCase, skip bool) (read []byte, err error, whileWriting, own int64) {
	td := t.TempDir()
	info := &metainfo.Info{Name: "a", Length: 2 * seekDataPiece, PieceLength: seekDataPiece, Pieces: make([]byte, 2*20)}
	if c.onDisk != nil {
		qt.Assert(t, qt.IsNil(os.WriteFile(filepath.Join(td, "a"), c.onDisk, 0o644)))
	}
	cl := NewFileOpts(NewFileClientOpts{
		ClientBaseDir:            td,
		PieceCompletion:          NewMapPieceCompletion(),
		UsePartFiles:             g.Some(false),
		DisableMmap:              true,
		SkipSeekDataWhileWriting: skip,
	})
	defer cl.Close()
	tor, err := cl.OpenTorrent(context.Background(), info, metainfo.Hash{1})
	qt.Assert(t, qt.IsNil(err))
	defer tor.Close()
	p0, p1 := tor.Piece(info.Piece(0)), tor.Piece(info.Piece(1))
	if c.writes != nil {
		c.writes(t, p0, p1)
	}
	w0, o0 := seekDataCount("seekDataWhileWriting"), seekDataCount("seekDataOwnHandle")
	var buf bytes.Buffer
	_, err = p0.(io.WriterTo).WriteTo(&buf)
	return buf.Bytes(), err, seekDataCount("seekDataWhileWriting") - w0, seekDataCount("seekDataOwnHandle") - o0
}

func writePiece(t *testing.T, p PieceImpl, b []byte) {
	_, err := p.WriteAt(b, 0)
	qt.Assert(t, qt.IsNil(err))
}

var seekDataCases = []seekDataCase{
	{name: "complete", writes: func(t *testing.T, p0, p1 PieceImpl) {
		writePiece(t, p0, bytes.Repeat([]byte{1}, seekDataPiece))
	}},
	// The file ends inside the piece: too short, not complete.
	{name: "short", writes: func(t *testing.T, p0, p1 PieceImpl) {
		writePiece(t, p0, bytes.Repeat([]byte{1}, seekDataPiece/2))
	}},
	// The file ends where the piece starts.
	{name: "empty", writes: func(t *testing.T, p0, p1 PieceImpl) {
		writePiece(t, p0, nil)
	}},
	// Piece 0 is a hole before the data of piece 1: zeroes, a wrong hash.
	{name: "hole", writes: func(t *testing.T, p0, p1 PieceImpl) {
		writePiece(t, p1, bytes.Repeat([]byte{2}, seekDataPiece))
	}},
	{name: "hole at the start of the piece", writes: func(t *testing.T, p0, p1 PieceImpl) {
		_, err := p0.WriteAt(bytes.Repeat([]byte{1}, 100), seekDataPiece-100)
		qt.Assert(t, qt.IsNil(err))
	}},
	{name: "absent"},
}

// With SkipSeekDataWhileWriting, a piece of a file the storage is writing is hashed without
// SEEK_DATA, and reads the same bytes, with the same error, as with SEEK_DATA: the holes read as
// zeroes, a file too short is read short.
func TestSkipSeekDataWhileWritingReadsTheSame(t *testing.T) {
	for _, c := range seekDataCases {
		t.Run(c.name, func(t *testing.T) {
			want, wantErr, _, _ := hashPiece0(t, c, false)
			got, gotErr, whileWriting, _ := hashPiece0(t, c, true)
			qt.Check(t, qt.DeepEquals(got, want))
			qt.Check(t, qt.Equals(gotErr == nil, wantErr == nil))
			qt.Check(t, qt.Equals(errorsIsUnexpectedEOF(gotErr), errorsIsUnexpectedEOF(wantErr)))
			qt.Check(t, qt.Equals(whileWriting, int64(0)))
		})
	}
	// The cases mean what they say.
	got, err, _, _ := hashPiece0(t, seekDataCases[0], true)
	qt.Check(t, qt.IsNil(err))
	qt.Check(t, qt.DeepEquals(got, bytes.Repeat([]byte{1}, seekDataPiece)))
	for _, i := range []int{1, 2, 5} {
		got, _, _, _ = hashPiece0(t, seekDataCases[i], true)
		qt.Check(t, qt.IsTrue(len(got) < seekDataPiece), qt.Commentf(seekDataCases[i].name))
	}
	got, err, _, _ = hashPiece0(t, seekDataCases[3], true)
	qt.Check(t, qt.IsNil(err))
	qt.Check(t, qt.DeepEquals(got, make([]byte, seekDataPiece)))
}

// Without the option, the hash of a file being written goes through SEEK_DATA, as before.
func TestSeekDataWhileWritingByDefault(t *testing.T) {
	_, err, whileWriting, _ := hashPiece0(t, seekDataCases[0], false)
	qt.Check(t, qt.IsNil(err))
	qt.Check(t, qt.Not(qt.Equals(whileWriting, int64(0))))
}

// The option is only for the writer handle: a file read on its own, with no writer open (found on
// the disk, complete), still goes through SEEK_DATA.
func TestSkipSeekDataWhileWritingKeepsItForFilesReadAlone(t *testing.T) {
	data := bytes.Repeat([]byte{3}, 2*seekDataPiece)
	got, err, whileWriting, own := hashPiece0(t, seekDataCase{name: "on disk", onDisk: data}, true)
	qt.Check(t, qt.IsNil(err))
	qt.Check(t, qt.DeepEquals(got, data[:seekDataPiece]))
	qt.Check(t, qt.Equals(whileWriting, int64(0)))
	qt.Check(t, qt.Not(qt.Equals(own, int64(0))))
}

func errorsIsUnexpectedEOF(err error) bool {
	return errors.Is(err, io.ErrUnexpectedEOF)
}
