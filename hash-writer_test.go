package torrent

import (
	"fmt"
	"testing"

	"github.com/go-quicktest/qt"
)

func TestHashWriterRejectsNegativeZeroes(t *testing.T) {
	hw := &hashWriter{hashCache: sha1HashCache}
	n, err := hw.WriteZeroes(-1)
	qt.Assert(t, qt.IsNotNil(err))
	qt.Assert(t, qt.Equals(n, int64(0)))
	qt.Assert(t, qt.Equals(hw.leadingZeroes, int64(0)))

	// Materialize after non-zero data and verify negative WriteZeroes is still rejected.
	_, err = hw.Write([]byte{1, 2, 3})
	qt.Assert(t, qt.IsNil(err))
	n, err = hw.WriteZeroes(-5)
	qt.Assert(t, qt.IsNotNil(err))
	qt.Assert(t, qt.Equals(n, int64(0)))
}

// Benchmarks hashWriter.Write on all-zero buffers: the leading-zero scan path that lets the hasher
// accumulate runs of zeroes instead of hashing them. Reports the scan throughput (B/s).
func BenchmarkHashWriterWriteZeroes(b *testing.B) {
	for _, size := range []int{4 << 10, 64 << 10, 1 << 20} {
		b.Run(fmt.Sprintf("%dKiB", size>>10), func(b *testing.B) {
			buf := make([]byte, size)
			// The buffer is all zeroes, so the writer never materializes a hash and every Write takes
			// the scan-for-non-zero path.
			hw := &hashWriter{hashCache: sha1HashCache}
			b.SetBytes(int64(size))
			for b.Loop() {
				hw.Write(buf)
			}
		})
	}
}
