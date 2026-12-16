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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-quicktest/qt"

	"github.com/anacrolix/torrent/internal/testutil"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// Many torrents served by one web seed host, with the Client-wide web seed plan and with the runs
// scheduler. Reports HTTP requests, bytes served against bytes needed, time spent scheduling under
// the Client lock, and how long a reader that arrives once the host is busy waits for its data.

const (
	wsBenchPieceLen   = 64 << 10
	wsBenchTorrentLen = 2 << 20
	wsBenchSliceLen   = 256 << 10
	wsBenchLatency    = 20 * time.Millisecond
)

type wsBenchTorrent struct {
	name string
	data []byte
	mi   *metainfo.MetaInfo
}

var (
	wsBenchTorrentsMu sync.Mutex
	wsBenchTorrents   []wsBenchTorrent
)

func wsBenchGetTorrents(n int) []wsBenchTorrent {
	wsBenchTorrentsMu.Lock()
	defer wsBenchTorrentsMu.Unlock()
	for len(wsBenchTorrents) < n {
		i := len(wsBenchTorrents)
		data := make([]byte, wsBenchTorrentLen)
		r := rand.NewChaCha8([32]byte{byte(i), byte(i >> 8)})
		r.Read(data)
		name := fmt.Sprintf("t%04d", i)
		tu := testutil.Torrent{Name: name, Files: []testutil.File{{Name: "data.bin", Data: string(data)}}}
		mi, _ := tu.Generate(wsBenchPieceLen)
		wsBenchTorrents = append(wsBenchTorrents, wsBenchTorrent{name, data, &mi})
	}
	return wsBenchTorrents[:n]
}

type wsBenchServer struct {
	*httptest.Server
	requests atomic.Int64
	served   atomic.Int64
}

type countingWriter struct {
	http.ResponseWriter
	n *atomic.Int64
}

func (w countingWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	w.n.Add(int64(n))
	return n, err
}

func newWsBenchServer(ts []wsBenchTorrent) *wsBenchServer {
	byPath := make(map[string][]byte, len(ts))
	for _, t := range ts {
		byPath["/"+t.name+"/data.bin"] = t.data
	}
	s := &wsBenchServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.requests.Add(1)
		data, ok := byPath[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		// Time to first byte, like a CDN or origin round trip.
		time.Sleep(wsBenchLatency)
		http.ServeContent(countingWriter{w, &s.served}, r, "data.bin", time.Time{}, bytes.NewReader(data))
	}))
	return s
}

// File storage whose Torrents all share one (uncapped) capacity, so they share one piece request
// order, as with storage that has a capacity.
type sharedCapacityStorage struct {
	storage.ClientImplCloser
	cap storage.TorrentCapacity
}

func (s sharedCapacityStorage) OpenTorrent(ctx context.Context, info *metainfo.Info, ih metainfo.Hash) (storage.TorrentImpl, error) {
	ti, err := s.ClientImplCloser.OpenTorrent(ctx, info, ih)
	ti.Capacity = s.cap
	return ti, err
}

type wsBenchResult struct {
	all, urgent  time.Duration
	reqs, served int64
}

func runWsBench(b *testing.B, n int, sharedOrder, urgent bool) wsBenchResult {
	ts := wsBenchGetTorrents(n + 1)
	srv := newWsBenchServer(ts)
	defer srv.Close()
	dir, err := os.MkdirTemp("", "ws-bench")
	qt.Assert(b, qt.IsNil(err))
	defer os.RemoveAll(dir)
	cfg := TestingConfig(b)
	cfg.DataDir = dir
	cfg.Seed = false
	cfg.NoUpload = true
	cfg.DisableTrackers = true
	cfg.NoDHT = true
	cfg.DisableTCP = true
	cfg.DisableUTP = true
	fileStorage := storage.NewFile(dir)
	if sharedOrder {
		f := func() (int64, bool) { return 0, false }
		cfg.DefaultStorage = sharedCapacityStorage{fileStorage, &f}
	} else {
		cfg.DefaultStorage = fileStorage
	}
	cl, err := NewClient(cfg)
	qt.Assert(b, qt.IsNil(err))
	defer cl.Close()
	add := func(bt wsBenchTorrent) *Torrent {
		t, _, err := cl.AddTorrentSpec(&TorrentSpec{
			AddTorrentOpts: AddTorrentOpts{InfoHash: bt.mi.HashInfoBytes(), InfoBytes: bt.mi.InfoBytes},
			Webseeds:       []string{srv.URL + "/"},
		})
		qt.Assert(b, qt.IsNil(err))
		return t
	}
	started := time.Now()
	var res wsBenchResult
	for _, bt := range ts[:n] {
		add(bt).DownloadAll()
	}
	if urgent {
		// Once the background torrents have filled the host's request slots, something needs one
		// torrent now, like a user opening a file.
		time.Sleep(200 * time.Millisecond)
		bt := ts[n]
		t := add(bt)
		<-t.GotInfo()
		urgentStarted := time.Now()
		r := t.NewReader()
		r.SetResponsive()
		got, err := io.ReadAll(r)
		r.Close()
		qt.Assert(b, qt.IsNil(err))
		qt.Assert(b, qt.IsTrue(bytes.Equal(got, bt.data)))
		res.urgent = time.Since(urgentStarted)
		t.DownloadAll()
	}
	qt.Assert(b, qt.IsTrue(cl.WaitAll()))
	res.all = time.Since(started)
	res.reqs = srv.requests.Load()
	res.served = srv.served.Load()
	return res
}

func BenchmarkWebseedScheduler(b *testing.B) {
	defer func(v uint64) { webseedRequestChunkSize = v }(webseedRequestChunkSize)
	webseedRequestChunkSize = wsBenchSliceLen
	defer func(v bool) { useRequestRuns = v }(useRequestRuns)
	torrentCounts := []int{16}
	if fullBenchMatrix() {
		torrentCounts = []int{16, 128, 512}
	}
	for _, n := range torrentCounts {
		for _, order := range []string{"separate", "shared"} {
			for _, urgent := range []bool{false, true} {
				for _, sched := range []string{"master", "runs"} {
					name := fmt.Sprintf("torrents=%d/order=%s/urgent=%v/sched=%s", n, order, urgent, sched)
					b.Run(name, func(b *testing.B) {
						useRequestRuns = sched == "runs"
						var reqs, served, schedNanos, schedRuns int64
						var urgentTotal time.Duration
						b.ResetTimer()
						for range b.N {
							n0, r0 := webseedSchedulerNanos.Load(), webseedSchedulerRuns.Load()
							res := runWsBench(b, n, order == "shared", urgent)
							reqs += res.reqs
							served += res.served
							schedNanos += webseedSchedulerNanos.Load() - n0
							schedRuns += webseedSchedulerRuns.Load() - r0
							urgentTotal += res.urgent
						}
						bN := float64(b.N)
						torrentBytes := float64(n * wsBenchTorrentLen)
						if urgent {
							torrentBytes += wsBenchTorrentLen
						}
						b.ReportMetric(float64(reqs)/bN, "http-reqs/op")
						b.ReportMetric(float64(served)/bN/torrentBytes, "served/needed")
						b.ReportMetric(float64(schedNanos)/bN/1e6, "sched-ms/op")
						b.ReportMetric(float64(schedRuns)/bN, "sched-runs/op")
						if urgent {
							b.ReportMetric(float64(urgentTotal.Milliseconds())/bN, "urgent-ms/op")
						}
					})
				}
			}
		}
	}
}
