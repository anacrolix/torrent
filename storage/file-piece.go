package storage

import (
	"errors"
	"expvar"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"log/slog"
	"os"

	g "github.com/anacrolix/generics"
	"github.com/anacrolix/missinggo/v2/panicif"

	"github.com/anacrolix/torrent/internal/zeroio"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/segments"
)

// Piece within File storage. This is created on demand.
type filePieceImpl struct {
	t *fileTorrentImpl
	p metainfo.Piece
	io.WriterAt
	io.ReaderAt
}

var _ interface {
	PieceImpl
	//PieceReaderer
	io.WriterTo
} = (*filePieceImpl)(nil)

func (me *filePieceImpl) Flush() (err error) {
	for fileIndex, extent := range me.fileExtents() {
		file := me.t.file(fileIndex)
		name := me.t.pathForWrite(&file)
		err1 := me.t.io.flush(name, extent.Start, extent.Length)
		if errors.Is(err1, fs.ErrNotExist) {
			// Nothing to flush in a file that isn't there. A complete file has no part file, and its
			// data was flushed before it got its final name.
			continue
		}
		if err1 != nil {
			err = errors.Join(err, fmt.Errorf("flushing %q:%v+%v: %w", name, extent.Start, extent.Length, err1))
		}
	}
	return
}

func (me *filePieceImpl) logger() *slog.Logger {
	return me.t.client.opts.Logger
}

func (me *filePieceImpl) pieceKey() metainfo.PieceKey {
	return metainfo.PieceKey{me.t.infoHash, me.p.Index()}
}

func (me *filePieceImpl) extent() segments.Extent {
	return segments.Extent{
		Start:  me.p.Offset(),
		Length: me.p.Length(),
	}
}

// The extents of the piece in files that are stored. Padding files aren't.
func (me *filePieceImpl) fileExtents() iter.Seq2[int, segments.Extent] {
	return func(yield func(int, segments.Extent) bool) {
		for i, e := range me.t.fileExtents(me.extent()) {
			if me.t.isPadding(i) {
				continue
			}
			if !yield(i, e) {
				return
			}
		}
	}
}

func (me *filePieceImpl) pieceFiles() iter.Seq[file] {
	return func(yield func(file) bool) {
		for fileIndex := range me.fileExtents() {
			f := me.t.file(fileIndex)
			if !yield(f) {
				return
			}
		}
	}
}

func (me *filePieceImpl) pieceCompletion() PieceCompletion {
	return me.t.pieceCompletion()
}

func (me *filePieceImpl) Completion() (c Completion) {
	c = me.t.getCompletion(me.p.Index())
	if !c.Ok && c.Err == nil && me.dataMissing() {
		// Nothing to hash: the piece can't be complete, and saying so lets it be requested right
		// away rather than after a check of everything already in storage.
		return Completion{Ok: true}
	}
	if !c.Ok || c.Err != nil {
		return c
	}
	if c.Complete {
		c = me.checkCompleteFileSizes()
	}
	return
}

func (me *filePieceImpl) iterFileSegments() iter.Seq2[int, segments.Extent] {
	return func(yield func(int, segments.Extent) bool) {
		pieceExtent := me.extent()
		noFiles := true
		for i, extent := range me.t.fileExtents(pieceExtent) {
			noFiles = false
			if !yield(i, extent) {
				return
			}
		}
		panicif.NotEq(noFiles, pieceExtent.Length == 0)
	}
}

// Reports whether a file of the piece is missing or too short to hold its part of it.
func (me *filePieceImpl) dataMissing() bool {
	for i, extent := range me.fileExtents() {
		file := me.t.file(i)
		file.mu.RLock()
		s, err := os.Stat(file.safeOsPath)
		if me.partFiles() && errors.Is(err, fs.ErrNotExist) {
			s, err = os.Stat(file.partFilePath())
		}
		file.mu.RUnlock()
		if errors.Is(err, fs.ErrNotExist) {
			return true
		}
		if err == nil && s.Size() < extent.End() {
			return true
		}
	}
	return false
}

// If a piece is complete, check constituent files have the minimum required sizes.
func (me *filePieceImpl) checkCompleteFileSizes() (c Completion) {
	c.Complete = true
	c.Ok = true
	for i, extent := range me.fileExtents() {
		file := me.t.file(i)
		file.mu.RLock()
		s, err := os.Stat(file.safeOsPath)
		if me.partFiles() && errors.Is(err, fs.ErrNotExist) {
			// Can we use shared files for this? Is it faster?
			s, err = os.Stat(file.partFilePath())
		}
		file.mu.RUnlock()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				me.logger().Warn(
					"error checking file size for piece marked as complete",
					"file", file.safeOsPath,
					"piece", me.p.Index(),
					"err", err)
				c.Complete = false
				me.markIncompletePieces(&file, 0)
				return
			}
			c.Err = fmt.Errorf("checking file %v: %w", file.safeOsPath, err)
			c.Complete = false
			return
		}
		if endsTooLarge(file, extent, s.Size()) {
			me.logger().Warn(
				"file too large for piece marked as complete",
				"piece", me.p.Index(),
				"file", file.safeOsPath,
				"size", s.Size(),
				"length", file.length())
			c.Err = me.pieceCompletion().Set(me.pieceKey(), g.Some(false))
			c.Complete = false
			return
		}
		if s.Size() < extent.End() {
			me.logger().Warn(
				"file too small for piece marked as complete",
				"piece", me.p.Index(),
				"file", file.safeOsPath,
				"size", s.Size(),
				"extent", extent)
			me.markIncompletePieces(&file, s.Size())
			c.Complete = false
			return
		}
	}
	return
}

func (me *filePieceImpl) markIncompletePieces(file *file, size int64) {
	if size >= file.length() {
		return
	}
	pieceLength := me.t.info.PieceLength
	begin := metainfo.PieceIndex((file.torrentOffset() + size) / pieceLength)
	end := metainfo.PieceIndex((file.torrentOffset() + file.length() + pieceLength - 1) / pieceLength)
	for p := begin; p < end; p++ {
		key := metainfo.PieceKey{
			InfoHash: me.t.infoHash,
			Index:    p,
		}
		err := me.pieceCompletion().Set(key, g.Some(false))
		if err != nil {
			me.logger().Error("error marking piece not complete", "piece", p, "err", err)
			return
		}
	}
}

// Reports whether the piece holds the end of the file, and the file has data past that end. No
// piece hash covers such data, so only the file size shows it.
func endsTooLarge(f file, extent segments.Extent, size int64) bool {
	return extent.End() == f.length() && size > f.length()
}

// Trims data past the end of the piece's files. The piece passed its hash, so that data isn't part
// of the torrent.
func (me *filePieceImpl) trimTooLarge() error {
	for i, extent := range me.fileExtents() {
		err := me.trimFileTooLarge(me.t.file(i), extent)
		if err != nil {
			return err
		}
	}
	return nil
}

func (me *filePieceImpl) trimFileTooLarge(file file, extent segments.Extent) error {
	file.mu.Lock()
	defer file.mu.Unlock()
	path := me.t.pathForWrite(&file)
	s, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		path = file.safeOsPath
		s, err = os.Stat(path)
	}
	if err != nil || !endsTooLarge(file, extent, s.Size()) {
		return nil
	}
	me.logger().Warn("trimming file longer than torrent", "file", path, "size", s.Size(), "length", file.length())
	// Opening for write truncates to the file length, and drops any read mapping of the old size.
	f, err := me.t.io.openForWrite(path, file.length())
	if err != nil {
		return err
	}
	err = f.Close()
	if err != nil {
		return err
	}
	// A cached writer is reused without truncating.
	s, err = os.Stat(path)
	if err == nil && endsTooLarge(file, extent, s.Size()) {
		err = fmt.Errorf("file %q has %v bytes, torrent has %v", path, s.Size(), file.length())
	}
	return err
}

func (me *filePieceImpl) MarkComplete() (err error) {
	err = me.trimTooLarge()
	if err != nil {
		return errors.Join(err, me.MarkNotComplete())
	}
	err = me.pieceCompletion().Set(me.pieceKey(), g.Some(true))
	if err != nil {
		return
	}
	if me.t.checkpoint != nil {
		err = me.t.checkpoint.queuePiece(me.pieceKey(), me.p.Length(), me.checkpointTargets())
		if err != nil {
			me.logger().Warn("error checkpointing completed piece", "piece", me.p.Index(), "err", err)
		}
	} else if pieceCompletionIsPersistent(me.pieceCompletion()) {
		err := me.Flush()
		if err != nil {
			me.logger().Warn("error flushing completed piece", "piece", me.p.Index(), "err", err)
		}
	}
	for f := range me.pieceFiles() {
		// Checking the file is complete costs a completion lookup per piece in it. Skip that when
		// there's no part file to promote, such as when rechecking data that's already complete.
		if !me.mightPromotePartFile(f) {
			continue
		}
		res := me.allFilePiecesComplete(f)
		if res.Err != nil {
			err = res.Err
			return
		}
		if !res.Ok {
			continue
		}
		err = me.promotePartFile(f)
		if err != nil {
			err = fmt.Errorf("error promoting part file %q: %w", f.safeOsPath, err)
			return
		}
	}
	return
}

// Reports whether every piece of the file is complete. The scan starts at the piece found
// incomplete last time: it's usually still incomplete, or when pieces complete in order, the next
// incomplete piece follows it. Scanning from the file's first piece instead made completing a file
// of N pieces in order cost O(N²) completion lookups. The hint only changes the order pieces are
// checked in, a true result still requires every piece to be complete.
func (me *filePieceImpl) allFilePiecesComplete(f file) (ret g.Result[bool]) {
	begin, end := f.beginPieceIndex(), f.endPieceIndex()
	start := int(f.incompleteHint.Load())
	if start < begin || start >= end {
		start = begin
	}
	for _, r := range [...][2]int{{start, end}, {begin, start}} {
		p := r[0]
		for cmpl := range GetPieceCompletionRange(me.t.pieceCompletion(), me.t.infoHash, r[0], r[1]) {
			if cmpl.Err != nil {
				ret.Err = fmt.Errorf("error getting completion for piece %d: %w", p, cmpl.Err)
				return
			}
			if !cmpl.Ok || !cmpl.Complete {
				f.incompleteHint.Store(int64(p))
				return
			}
			p++
		}
		panicif.NotEq(p, r[1])
	}
	ret.SetOk(true)
	return
}

func (me *filePieceImpl) MarkNotComplete() (err error) {
	err = me.pieceCompletion().Set(me.pieceKey(), g.Some(false))
	if err != nil {
		return
	}
	for f := range me.pieceFiles() {
		err = me.onFileNotComplete(f)
		if err != nil {
			err = fmt.Errorf("preparing incomplete file %q: %w", f.safeOsPath, err)
			return
		}
	}
	return

}

// Whether promotePartFile could have anything to do. Pieces are written before they're marked
// complete, so the part file for an incomplete file exists by the time its last piece completes.
func (me *filePieceImpl) mightPromotePartFile(f file) bool {
	if !me.partFiles() {
		return false
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	_, err := os.Stat(f.partFilePath())
	// Only skip if it definitely doesn't exist.
	return !errors.Is(err, fs.ErrNotExist)
}

func (me *filePieceImpl) promotePartFile(f file) (err error) {
	if !me.partFiles() {
		return nil
	}
	// Flush the part file before promotion so its contents are durable.
	err = me.t.io.flush(f.partFilePath(), 0, f.length())
	// Another piece of the file can have promoted it already.
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		me.logger().Warn("error flushing file before promotion", "file", f.partFilePath(), "err", err)
		err = nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.race++
	renamed, err := me.exclRenameIfExists(f.partFilePath(), f.safeOsPath)
	if err != nil {
		return
	}
	if !renamed {
		return
	}
	modes := me.t.client.opts.modes()
	if modes.keep {
		return
	}
	err = os.Chmod(f.safeOsPath, modes.file&^0o222)
	if err != nil {
		me.logger().Info("error setting promoted file to read-only", "file", f.safeOsPath, "err", err)
		err = nil
	}
	return
}

// Rename from if it exists. Fails with an error matching fs.ErrExist if to exists too, rather than
// replacing it.
func (me *filePieceImpl) exclRenameIfExists(from, to string) (renamed bool, err error) {
	err = me.t.io.rename(from, to)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
		return
	}
	renamed = true
	me.logger().Debug("renamed file", "from", from, "to", to)
	return
}

func (me *filePieceImpl) onFileNotComplete(f file) (err error) {
	if !me.partFiles() {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.race++
	_, err = me.exclRenameIfExists(f.safeOsPath, f.partFilePath())
	if err != nil {
		err = fmt.Errorf("restoring part file: %w", err)
		return
	}
	return
}

func (me *filePieceImpl) partFiles() bool {
	return me.t.partFiles()
}

func (me *filePieceImpl) checkpointTargets() []fileCheckpointTarget {
	targets := make([]fileCheckpointTarget, 0, len(me.t.files))
	seen := make(map[string]struct{})
	for fileIndex := range me.fileExtents() {
		f := me.t.file(fileIndex)
		primary := me.t.pathForWrite(&f)
		if _, ok := seen[primary]; ok {
			continue
		}
		seen[primary] = struct{}{}
		target := fileCheckpointTarget{
			primary: primary,
			length:  f.length(),
		}
		if primary != f.safeOsPath {
			target.fallback = f.safeOsPath
		}
		targets = append(targets, target)
	}
	return targets
}

func (me *filePieceImpl) WriteTo(w io.Writer) (n int64, err error) {
	for fileIndex, extent := range me.iterFileSegments() {
		var n1 int64
		n1, err = me.writeFileTo(w, fileIndex, extent)
		n += n1
		if err != nil {
			return
		}
		panicif.GreaterThan(n1, extent.Length)
		if n1 < extent.Length {
			return
		}
		panicif.NotEq(n1, extent.Length)
	}
	return
}

var (
	packageExpvarMap = expvar.NewMap("torrentStorage")
)

type limitWriter struct {
	rem int64
	w   io.Writer
}

func (me *limitWriter) Write(p []byte) (n int, err error) {
	n, err = me.w.Write(p[:min(int64(len(p)), me.rem)])
	me.rem -= int64(n)
	if err != nil {
		return
	}
	p = p[n:]
	if len(p) > 0 {
		err = io.ErrShortWrite
	}
	return
}

func (me *filePieceImpl) writeFileTo(w io.Writer, fileIndex int, extent segments.Extent) (written int64, err error) {
	if me.t.isPadding(fileIndex) {
		return zeroio.WriteZeroes(w, extent.Length)
	}
	file := me.t.file(fileIndex)
	// Do we want io.WriterTo here, or are we happy to let that be type asserted in io.CopyN?
	var f fileReader
	f, err = me.t.openFile(file)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
		return
	}
	defer f.Close()
	panicif.GreaterThan(extent.End(), file.FileInfo.Length)
	extentRemaining := extent.Length
	var dataOffset int64
	dataOffset, err = f.seekDataOrEof(extent.Start)
	if err != nil {
		err = fmt.Errorf("seeking to start of extent: %w", err)
		return
	}
	if dataOffset < extent.Start {
		// File is too short.
		return
	}
	if dataOffset > extent.Start {
		// Write zeroes until the end of the hole we're in.
		var n1 int64
		n := min(dataOffset-extent.Start, extent.Length)
		n1, err = zeroio.WriteZeroes(w, n)
		packageExpvarMap.Add("bytesReadSkippedHole", n1)
		written += n1
		if err != nil {
			return
		}
		panicif.NotEq(n1, n)
		extentRemaining -= n1
	}
	n1, err := f.writeToN(w, extentRemaining)
	packageExpvarMap.Add("bytesReadNotSkipped", n1)
	written += n1
	return
}

//
//// TODO: Just implement StorageReader already.
//func (me *filePieceImpl) NewReader() (PieceReader, error) {
//
//}
