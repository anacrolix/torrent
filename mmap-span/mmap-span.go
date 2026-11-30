package mmapSpan

import (
	"errors"
	"io"
	"io/fs"
	"sync"

	"github.com/anacrolix/missinggo/v2/panicif"

	"github.com/anacrolix/torrent/segments"
)

type Mmap interface {
	Flush() error
	Unmap() error
	Bytes() []byte
}

type MMapSpan struct {
	mu             sync.RWMutex
	closed         bool
	mMaps          []Mmap
	segmentLocater segments.Index
}

func New(mMaps []Mmap, index segments.Index) *MMapSpan {
	return &MMapSpan{
		mMaps:          mMaps,
		segmentLocater: index,
	}
}

func (ms *MMapSpan) Flush() (err error) {
	ms.mu.RLock()
	defer ms.mu.RUnlock()
	for _, mMap := range ms.mMaps {
		err = errors.Join(err, mMap.Flush())
	}
	return
}

func (ms *MMapSpan) Close() (err error) {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	for _, mMap := range ms.mMaps {
		err = errors.Join(err, mMap.Unmap())
	}
	// This is for issue 211.
	ms.mMaps = nil
	ms.closed = true
	return
}

func (ms *MMapSpan) ReadAt(p []byte, off int64) (n int, err error) {
	// log.Printf("reading %v bytes at %v", len(p), off)
	ms.mu.RLock()
	defer ms.mu.RUnlock()
	if ms.closed {
		err = fs.ErrClosed
		return
	}
	n = ms.locateCopy(false, p, off)
	if n != len(p) {
		err = io.EOF
	}
	return
}

// Zeroes is a Mmap for a segment that isn't stored, such as a BEP 47 padding file: it reads as
// zeroes, and writes to it are dropped.
var Zeroes Mmap = zeroes{}

type zeroes struct{}

func (zeroes) Flush() error  { return nil }
func (zeroes) Unmap() error  { return nil }
func (zeroes) Bytes() []byte { return nil }

func (ms *MMapSpan) locateCopy(write bool, p []byte, off int64) (n int) {
	for i, e := range ms.segmentLocater.LocateIter(segments.Extent{Start: off, Length: int64(len(p))}) {
		var _n int
		if _, ok := ms.mMaps[i].(zeroes); ok {
			_n = int(e.Length)
			if !write {
				clear(p[:_n])
			}
		} else {
			mMapBytes := ms.mMaps[i].Bytes()[e.Start:]
			if write {
				_n = copy(mMapBytes, p)
			} else {
				_n = copy(p, mMapBytes)
			}
		}
		p = p[_n:]
		n += _n
		panicif.NotEq(segments.Int(_n), e.Length)
	}
	return
}

func (ms *MMapSpan) WriteAt(p []byte, off int64) (n int, err error) {
	// log.Printf("writing %v bytes at %v", len(p), off)
	ms.mu.RLock()
	defer ms.mu.RUnlock()
	if ms.closed {
		err = fs.ErrClosed
		return
	}
	n = ms.locateCopy(true, p, off)
	if n != len(p) {
		err = io.ErrShortWrite
	}
	return
}
