//go:build openbsd

package storage

import (
	"io"
	"os"

	"github.com/edsrzf/mmap-go"
	"golang.org/x/sys/unix"
)

const fsyncOpenFlag = os.O_RDONLY

func seekData(f *os.File, offset int64) (ret int64, err error) {
	// OpenBSD does not support SEEK_DATA/SEEK_HOLE.
	return f.Seek(offset, io.SeekStart)
}

var pageSize = unix.Getpagesize()

func msync(mm mmap.MMap, offset, nbytes int) error {
	getDown := offset % pageSize
	return unix.Msync(mm[offset-getDown:offset+nbytes], unix.MS_SYNC)
}
