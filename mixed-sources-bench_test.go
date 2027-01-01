package torrent

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-quicktest/qt"
	"golang.org/x/time/rate"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// One Torrent downloaded from a web seed and BitTorrent seeders at once. Reports how the web seed
// was used (HTTP requests, how many were small, bytes served against bytes needed) and how much of
// what the sources sent was wasted.

const (
	mixedBenchPieceLen = 256 << 10
	mixedBenchLen      = 64 << 20
	// Stands in for the 64 MiB default against a torrent small enough to benchmark.
	mixedBenchSliceLen = 8 << 20
	// Time to first byte of a web seed response, like a CDN round trip.
	mixedBenchLatency = 20 * time.Millisecond
	// A request for less than this is "small".
	mixedBenchSmallRequest = 1 << 20
)

type mixedBenchData struct {
	dir  string
	data []byte
	mi   *metainfo.MetaInfo
}

var mixedBenchDataOnce = sync.OnceValue(func() (ret mixedBenchData) {
	dir, err := os.MkdirTemp("", "mixed-bench-seed")
	if err != nil {
		panic(err)
	}
	ret.dir = dir
	ret.data = make([]byte, mixedBenchLen)
	rand.NewChaCha8([32]byte{1}).Read(ret.data)
	root := filepath.Join(dir, "mixed")
	if err := os.MkdirAll(root, 0o755); err != nil {
		panic(err)
	}
	if err := os.WriteFile(filepath.Join(root, "data.bin"), ret.data, 0o644); err != nil {
		panic(err)
	}
	info := metainfo.Info{PieceLength: mixedBenchPieceLen}
	if err := info.BuildFromFilePath(root); err != nil {
		panic(err)
	}
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		panic(err)
	}
	ret.mi = &metainfo.MetaInfo{InfoBytes: infoBytes}
	return
})

type mixedBenchServer struct {
	*httptest.Server
	requests, small, served, requested atomic.Int64
}

// Writes through a limiter shared by the whole server, so the web seed has a total bandwidth.
type throttledResponseWriter struct {
	http.ResponseWriter
	ctx     context.Context
	limiter *rate.Limiter
	n       *atomic.Int64
}

func (w throttledResponseWriter) Write(b []byte) (total int, err error) {
	for len(b) > 0 {
		chunk := b[:min(len(b), 16<<10)]
		if w.limiter != nil {
			if err = w.limiter.WaitN(w.ctx, len(chunk)); err != nil {
				return
			}
		}
		var n int
		n, err = w.ResponseWriter.Write(chunk)
		total += n
		w.n.Add(int64(n))
		if err != nil {
			return
		}
		b = b[n:]
	}
	return
}

func rangeHeaderLength(h string, full int64) int64 {
	spec, ok := strings.CutPrefix(h, "bytes=")
	if !ok {
		return full
	}
	first, last, ok := strings.Cut(spec, "-")
	if !ok {
		return full
	}
	a, err := strconv.ParseInt(first, 10, 64)
	if err != nil {
		return full
	}
	b, err := strconv.ParseInt(last, 10, 64)
	if err != nil {
		return full - a
	}
	return b - a + 1
}

func newMixedBenchServer(data []byte, bytesPerSec int) *mixedBenchServer {
	s := &mixedBenchServer{}
	var limiter *rate.Limiter
	if bytesPerSec != 0 {
		limiter = rate.NewLimiter(rate.Limit(bytesPerSec), 64<<10)
	}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.requests.Add(1)
		length := rangeHeaderLength(r.Header.Get("Range"), int64(len(data)))
		s.requested.Add(length)
		if length < mixedBenchSmallRequest {
			s.small.Add(1)
		}
		time.Sleep(mixedBenchLatency)
		http.ServeContent(
			throttledResponseWriter{w, r.Context(), limiter, &s.served},
			r, "data.bin", time.Time{}, bytes.NewReader(data))
	}))
	return s
}

type mixedBenchSeeders struct {
	clients []*Client
}

func newMixedBenchSeeders(b testing.TB, n int, bytesPerSec int) (ret mixedBenchSeeders) {
	d := mixedBenchDataOnce()
	for range n {
		cfg := TestingConfig(b)
		cfg.DataDir = d.dir
		cfg.Seed = true
		cfg.DisableUTP = true
		cfg.DisableWebseeds = true
		cfg.KeepAliveTimeout = 2 * time.Minute
		cfg.MaxAllocPeerRequestDataPerConn = 1 << 20
		cfg.DefaultStorage = storage.NewFileOpts(storage.NewFileClientOpts{
			ClientBaseDir:   d.dir,
			PieceCompletion: storage.NewMapPieceCompletion(),
		})
		if bytesPerSec != 0 {
			cfg.UploadRateLimiter = rate.NewLimiter(rate.Limit(bytesPerSec), 256<<10)
		}
		cl, err := NewClient(cfg)
		qt.Assert(b, qt.IsNil(err))
		b.Cleanup(func() { cl.Close() })
		t, err := cl.AddTorrent(d.mi)
		qt.Assert(b, qt.IsNil(err))
		qt.Assert(b, qt.IsNil(t.VerifyDataContext(b.Context())))
		qt.Assert(b, qt.Equals(t.BytesMissing(), 0))
		ret.clients = append(ret.clients, cl)
	}
	return
}

type mixedBenchResult struct {
	wall                       time.Duration
	firstByte                  time.Duration
	httpReqs, httpSmall        int64
	httpServed, httpRequested  int64
	wsUseful, peerUseful       int64
	wsWastedChunks, peerWasted int64
	// For a paced reader: bytes held beyond what the reader had asked for when it was halfway, and
	// the furthest it fell behind its pace.
	ahead int64
	lag   time.Duration
}

type mixedBenchOpts struct {
	seeders mixedBenchSeeders
	// Bytes per second for the whole web seed. Zero for no web seed.
	webseedRate int
	// Read the torrent through a Reader instead of DownloadAll.
	stream bool
	// With stream, read at this many bytes per second with mixedBenchPacedReadahead, like a player.
	// Zero reads as fast as the data arrives, with the default readahead.
	pace int
}

const mixedBenchPacedReadahead = 2 << 20

func runMixedBench(b testing.TB, opts mixedBenchOpts) (res mixedBenchResult) {
	d := mixedBenchDataOnce()
	var srv *mixedBenchServer
	if opts.webseedRate != 0 {
		srv = newMixedBenchServer(d.data, opts.webseedRate)
		defer srv.Close()
	}
	dir, err := os.MkdirTemp("", "mixed-bench-leech")
	qt.Assert(b, qt.IsNil(err))
	defer os.RemoveAll(dir)
	cfg := TestingConfig(b)
	cfg.DataDir = dir
	cfg.Seed = false
	cfg.NoUpload = true
	cfg.DisableUTP = true
	cfg.KeepAliveTimeout = 2 * time.Minute
	cfg.DefaultStorage = storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir:   dir,
		PieceCompletion: storage.NewMapPieceCompletion(),
	})
	cl, err := NewClient(cfg)
	qt.Assert(b, qt.IsNil(err))
	defer cl.Close()
	spec := &TorrentSpec{
		AddTorrentOpts: AddTorrentOpts{InfoHash: d.mi.HashInfoBytes(), InfoBytes: d.mi.InfoBytes},
	}
	if srv != nil {
		spec.Webseeds = []string{srv.URL + "/"}
	}
	started := time.Now()
	t, _, err := cl.AddTorrentSpec(spec)
	qt.Assert(b, qt.IsNil(err))
	for _, s := range opts.seeders.clients {
		t.AddClientPeer(s)
	}
	if opts.stream {
		r := t.NewReader()
		if opts.pace != 0 {
			r.SetReadahead(mixedBenchPacedReadahead)
		}
		var first [1]byte
		_, err := io.ReadFull(r, first[:])
		qt.Assert(b, qt.IsNil(err))
		res.firstByte = time.Since(started)
		if opts.pace == 0 {
			n, err := io.Copy(io.Discard, r)
			qt.Assert(b, qt.IsNil(err))
			qt.Assert(b, qt.Equals(n, int64(mixedBenchLen-1)))
		} else {
			buf := make([]byte, 64<<10)
			readStarted := time.Now()
			for pos := int64(1); pos < mixedBenchLen; {
				n, err := io.ReadFull(r, buf[:min(int64(len(buf)), mixedBenchLen-pos)])
				qt.Assert(b, qt.IsNil(err))
				was := pos
				pos += int64(n)
				if was < mixedBenchLen/2 && pos >= mixedBenchLen/2 {
					// How much the Torrent has that the reader hasn't asked for yet.
					res.ahead = max(0, t.BytesCompleted()-pos-mixedBenchPacedReadahead)
				}
				due := readStarted.Add(time.Duration(float64(pos) / float64(opts.pace) * float64(time.Second)))
				if d := time.Until(due); d > 0 {
					time.Sleep(d)
				} else {
					res.lag = max(res.lag, -d)
				}
			}
		}
		r.Close()
	} else {
		t.DownloadAll()
		select {
		case <-t.Complete().On():
		case <-time.After(2 * time.Minute):
			cl.WriteStatus(os.Stderr)
			b.Fatal("timed out")
		}
	}
	res.wall = time.Since(started)
	stats := t.Stats()
	res.wsUseful = stats.WebSeeds.BytesReadUsefulData.Int64()
	res.peerUseful = stats.PeerConns.BytesReadUsefulData.Int64()
	res.wsWastedChunks = stats.WebSeeds.ChunksReadWasted.Int64()
	res.peerWasted = stats.PeerConns.ChunksReadWasted.Int64()
	if srv != nil {
		res.httpReqs = srv.requests.Load()
		res.httpSmall = srv.small.Load()
		res.httpServed = srv.served.Load()
		res.httpRequested = srv.requested.Load()
	}
	return
}

// Whether the scheduler benchmarks run every combination. Each iteration downloads real data at a
// limited rate and takes seconds, and CI runs every benchmark a few times (just test), so by default
// they run one representative case per scheduler. Set TORRENT_BENCH_FULL=1 for the whole matrix.
func fullBenchMatrix() bool {
	return os.Getenv("TORRENT_BENCH_FULL") != ""
}

func BenchmarkMixedSources(b *testing.B) {
	defer func(v uint64) { webseedRequestChunkSize = v }(webseedRequestChunkSize)
	webseedRequestChunkSize = mixedBenchSliceLen
	const (
		webseedRate = 16 << 20
		seederRate  = 4 << 20
		// For mode=paced: slower than the web seed alone, so it has to wait for the reader.
		pace = 8 << 20
	)
	defer func(v bool) { useRequestRuns = v }(useRequestRuns)
	allSeeders, modes := []int{4}, []string{"all", "stream"}
	if fullBenchMatrix() {
		allSeeders, modes = []int{0, 1, 4, 8}, []string{"all", "stream", "paced"}
	}
	for _, numSeeders := range allSeeders {
		seeders := newMixedBenchSeeders(b, numSeeders, seederRate)
		for _, mode := range modes {
			if mode == "paced" && numSeeders != 0 && numSeeders != 4 {
				continue
			}
			for _, sched := range []string{"master", "runs"} {
				b.Run(fmt.Sprintf("seeders=%d/mode=%s/sched=%s", numSeeders, mode, sched), func(b *testing.B) {
					useRequestRuns = sched == "runs"
					var sum mixedBenchResult
					b.ResetTimer()
					for range b.N {
						opts := mixedBenchOpts{
							seeders:     seeders,
							webseedRate: webseedRate,
							stream:      mode != "all",
						}
						if mode == "paced" {
							opts.pace = pace
						}
						res := runMixedBench(b, opts)
						sum.wall += res.wall
						sum.firstByte += res.firstByte
						sum.httpReqs += res.httpReqs
						sum.httpSmall += res.httpSmall
						sum.httpServed += res.httpServed
						sum.httpRequested += res.httpRequested
						sum.wsUseful += res.wsUseful
						sum.peerUseful += res.peerUseful
						sum.wsWastedChunks += res.wsWastedChunks
						sum.peerWasted += res.peerWasted
						sum.ahead += res.ahead
						sum.lag += res.lag
					}
					n := float64(b.N)
					b.ReportMetric(float64(sum.httpReqs)/n, "http-reqs/op")
					b.ReportMetric(float64(sum.httpSmall)/n, "http-small-reqs/op")
					// Bytes the web seed sent that the Torrent didn't need from it.
					b.ReportMetric(float64(sum.httpServed-sum.wsUseful)/n/(1<<20), "http-wasted-MiB/op")
					b.ReportMetric(float64(sum.wsUseful)/n/(1<<20), "webseed-MiB/op")
					b.ReportMetric(float64(sum.peerUseful)/n/(1<<20), "peer-MiB/op")
					b.ReportMetric(float64(sum.peerWasted)/n, "peer-wasted-chunks/op")
					if mode == "paced" {
						b.ReportMetric(float64(sum.ahead)/n/(1<<20), "unasked-MiB/op")
						b.ReportMetric(float64(sum.lag.Milliseconds())/n, "max-lag-ms/op")
					} else {
						b.ReportMetric(float64(mixedBenchLen)/(1<<20)/(sum.wall.Seconds()/n), "MiB/s")
					}
					if mode != "all" {
						b.ReportMetric(float64(sum.firstByte.Milliseconds())/n, "first-byte-ms/op")
					}
				})
			}
		}
	}
}
