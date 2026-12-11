package torrent

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/go-quicktest/qt"
	"golang.org/x/time/rate"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

func setRequestRuns(t testing.TB, on bool) {
	was := useRequestRuns
	useRequestRuns = on
	t.Cleanup(func() { useRequestRuns = was })
}

func setWebseedSliceLen(t testing.TB, n uint64) {
	was := webseedRequestChunkSize
	webseedRequestChunkSize = n
	t.Cleanup(func() { webseedRequestChunkSize = was })
}

const (
	runsTestPieceLen       = 256 << 10
	runsTestNumPieces      = 16
	runsTestChunksPerPiece = runsTestPieceLen / defaultChunkSize
	runsTestNumChunks      = runsTestNumPieces * runsTestChunksPerPiece
)

// A Torrent with info and no data, every piece wanted, and a peer that has everything and is ready
// to be asked for it.
func newRunsTestTorrent(t testing.TB) (tor *Torrent, peer *PeerConn) {
	return newRunsTestTorrentOfPieces(t, runsTestNumPieces)
}

func newRunsTestTorrentOfPieces(t testing.TB, numPieces int) (tor *Torrent, peer *PeerConn) {
	setRequestRuns(t, true)
	cl := newTestingClient(t)
	tor, _ = cl.AddTorrentOpt(AddTorrentOpts{
		InfoHash: testingTorrentInfoHash,
		Storage:  &storageClient{},
	})
	qt.Assert(t, qt.IsNil(tor.setInfoUnlocked(&metainfo.Info{
		Pieces:      make([]byte, numPieces*metainfo.HashSize),
		PieceLength: runsTestPieceLen,
		Length:      runsTestPieceLen * int64(numPieces),
	})))
	cl.lock()
	defer cl.unlock()
	for i := range tor.numPieces() {
		tor.pieces[i].priority.Raise(PiecePriorityNormal)
		tor.updatePiecePriorityNoRequests(i)
	}
	peer = cl.newConnection(nil, newConnectionOpts{network: "test"})
	peer.setTorrent(tor)
	// Buffers what the peer is sent, without a goroutine to write it anywhere.
	peer.initMessageWriter()
	tor.conns[peer] = struct{}{}
	peer.onPeerSentHaveAll()
	peer.wireState.RecvUnchoke()
	// A pipeline of 32 requests.
	peer.peakRequests = 16
	return
}

// A web seed response being read at next, at chunksPerSec, that owns [next, end).
func addTestRun(tor *Torrent, begin, next, end RequestIndex, chunksPerSec float64) *webseedRequest {
	wr := &webseedRequest{
		ws:      &WebSeed{t: tor},
		begin:   begin,
		next:    next,
		end:     end,
		httpEnd: end,
		rate:    runRate{markAt: time.Now(), markNext: next, perSec: chunksPerSec, measured: true},
	}
	tor.insertWebseedRun(wr)
	return wr
}

func peerRequests(p *PeerConn) (ret []RequestIndex) {
	p.requestIndexes().Requests.Iterate(func(r RequestIndex) bool {
		ret = append(ret, r)
		return true
	})
	return
}

func TestWebseedRunAt(t *testing.T) {
	tor, _ := newRunsTestTorrent(t)
	a := addTestRun(tor, 32, 40, 64, 16)
	b := addTestRun(tor, 0, 0, 16, 16)
	c := addTestRun(tor, 64, 64, 128, 16)
	qt.Assert(t, qt.HasLen(tor.webseedRuns, 3))
	for i, want := range []*webseedRequest{b, a, c} {
		qt.Check(t, qt.Equals(tor.webseedRuns[i], want))
	}
	for r, want := range map[RequestIndex]*webseedRequest{
		0: b, 15: b, 16: nil, 31: nil,
		// Chunks a run has already read aren't its territory.
		32: nil, 39: nil,
		40: a, 63: a, 64: c, 127: c, 128: nil,
	} {
		qt.Check(t, qt.Equals(tor.webseedRunAt(r), want), qt.Commentf("request index %v", r))
	}
	// A run stops where the next one starts, and at the end of its slice.
	qt.Check(t, qt.Equals(tor.webseedRunLimit(16), 40))
	setWebseedSliceLen(t, 4*runsTestPieceLen)
	qt.Check(t, qt.Equals(tor.webseedRunLimit(128), 192))
	qt.Check(t, qt.Equals(tor.webseedRunLimit(200), runsTestNumChunks))
}

func TestWantedExtent(t *testing.T) {
	tor, _ := newRunsTestTorrent(t)
	cl := tor.cl
	cl.lock()
	defer cl.unlock()
	setPriority := func(piece int, prio PiecePriority) {
		tor.pieces[piece].priority = prio
		tor.updatePiecePriorityNoRequests(piece)
	}
	const cpp = runsTestChunksPerPiece
	// Everything is wanted.
	qt.Check(t, qt.Equals(tor.wantedExtent(0, runsTestNumChunks, 16), runsTestNumChunks))
	// One unwanted piece is read through, to get to the wanted ones after it.
	setPriority(2, PiecePriorityNone)
	qt.Check(t, qt.Equals(tor.wantedExtent(0, runsTestNumChunks, cpp), runsTestNumChunks))
	// Two aren't.
	setPriority(3, PiecePriorityNone)
	qt.Check(t, qt.Equals(tor.wantedExtent(0, runsTestNumChunks, cpp), 2*cpp))
	// Nothing wanted nearby.
	qt.Check(t, qt.Equals(tor.wantedExtent(2*cpp, runsTestNumChunks, cpp-1), 2*cpp))
	// The limit holds.
	qt.Check(t, qt.Equals(tor.wantedExtent(0, cpp, cpp), cpp))
}

// A peer takes chunks nobody owns before it touches a web seed's run.
func TestFillRequestsTakesFreeChunksFirst(t *testing.T) {
	tor, peer := newRunsTestTorrent(t)
	cl := tor.cl
	cl.lock()
	defer cl.unlock()
	const runEnd = 8 * runsTestChunksPerPiece
	run := addTestRun(tor, 0, 0, runEnd, 64)
	room := int(peer.nominalMaxRequests())
	peer.fillRequests()
	got := peerRequests(peer)
	qt.Assert(t, qt.HasLen(got, room))
	for _, r := range got {
		qt.Check(t, qt.IsTrue(r >= runEnd), qt.Commentf("request %v is in the run", r))
	}
	qt.Check(t, qt.Equals(run.end, runEnd))
	qt.Check(t, qt.IsTrue(peer.wireState.Interested()))
}

// With nothing free, a peer takes whole pieces from the far end of the run with the most left, and
// the run's territory shrinks to match.
func TestFillRequestsNibblesFarEndOfLongestRun(t *testing.T) {
	tor, peer := newRunsTestTorrent(t)
	cl := tor.cl
	cl.lock()
	defer cl.unlock()
	const cpp = runsTestChunksPerPiece
	short := addTestRun(tor, 0, 0, 4*cpp, 16)
	long := addTestRun(tor, 4*cpp, 4*cpp, runsTestNumChunks, 16)
	room := int(peer.nominalMaxRequests())
	peer.fillRequests()
	got := peerRequests(peer)
	qt.Assert(t, qt.HasLen(got, room))
	qt.Check(t, qt.Equals(short.end, 4*cpp))
	qt.Check(t, qt.Equals(long.end, RequestIndex(runsTestNumChunks-room)))
	qt.Check(t, qt.Equals(long.end%cpp, 0))
	for i, r := range got {
		qt.Check(t, qt.Equals(r, long.end+RequestIndex(i)))
	}
	// Each chunk still has one owner.
	for _, r := range got {
		qt.Check(t, qt.IsNil(tor.webseedRunAt(r)))
	}
}

// A peer doesn't take what the run will have read before the peer could deliver it.
func TestFillRequestsLeavesWhatRunReachesFirst(t *testing.T) {
	tor, peer := newRunsTestTorrent(t)
	cl := tor.cl
	cl.lock()
	defer cl.unlock()
	// The peer has delivered a chunk a second. A pipeline of 32 takes it 32 seconds.
	peer._stats.BytesReadUsefulData.Add(int64(defaultChunkSize))
	peer.cumulativeExpectedToReceiveChunks = time.Second
	qt.Assert(t, qt.IsTrue(peer.downloadRate() > 0))
	eta := peer.deliveryTime(int(peer.nominalMaxRequests()))
	qt.Assert(t, qt.IsTrue(eta > 20*time.Second), qt.Commentf("%v", eta))
	// The run reads the whole torrent in 4 seconds.
	run := addTestRun(tor, 0, 0, runsTestNumChunks, runsTestNumChunks/4)
	peer.fillRequests()
	qt.Check(t, qt.HasLen(peerRequests(peer), 0))
	qt.Check(t, qt.Equals(run.end, runsTestNumChunks))
	// It stays interested: the run could fail.
	qt.Check(t, qt.IsTrue(peer.wireState.Interested()))
}

// Chunks a reader is blocked on go to whoever is likely to be first: the peer, until the run has
// shown what it can do, and then the run for what it's about to read.
func TestFillRequestsReaderPieces(t *testing.T) {
	tor, peer := newRunsTestTorrent(t)
	cl := tor.cl
	const cpp = runsTestChunksPerPiece
	cl.lock()
	defer cl.unlock()
	// What a reader blocked at the start, with two pieces of readahead, does to priorities.
	tor._readerNowPieces.Add(0)
	tor._readerReadaheadPieces.AddRange(1, 3)
	for i := range 3 {
		tor.updatePiecePriorityNoRequests(i)
	}
	qt.Assert(t, qt.Equals(tor.piece(0).purePriority(), PiecePriorityNow))
	// The run reads the whole torrent in a second, so everything the reader wants is within
	// webseedRunMinDuration of it.
	run := addTestRun(tor, 0, 0, runsTestNumChunks, runsTestNumChunks)
	peer.fillRequests()
	got := peerRequests(peer)
	// The run hasn't delivered anything yet, so the piece the reader is blocked on is raced.
	qt.Assert(t, qt.IsTrue(len(got) >= cpp))
	for i, r := range got[:cpp] {
		qt.Check(t, qt.Equals(r, RequestIndex(i)))
	}
	// Racing doesn't take the chunks from the run.
	qt.Check(t, qt.Equals(tor.webseedRunAt(0), run))
	// The readahead pieces are left to the run. What room is left goes on the far end.
	for _, r := range got[cpp:] {
		qt.Check(t, qt.IsTrue(r >= run.end), qt.Commentf("request %v", r))
	}
	qt.Check(t, qt.IsTrue(run.end >= 3*cpp))

	// Once the run is delivering, and the peer is known to be slower, the blocked piece is left
	// to the run too.
	for _, r := range got {
		tor.cancelRequest(r)
	}
	peer.requestIndexes().Cancelled.Clear()
	peer._stats.BytesReadUsefulData.Add(int64(defaultChunkSize))
	peer.cumulativeExpectedToReceiveChunks = time.Second
	run.next = 1
	run.rate.markNext = 1
	peer.fillRequests()
	for _, r := range peerRequests(peer) {
		if r == 0 {
			// Behind the run, and nothing here marked it received.
			continue
		}
		qt.Check(t, qt.IsFalse(tor.pieceWantedByReader(tor.pieceIndexOfRequestIndex(r))),
			qt.Commentf("request %v", r))
	}
}

func assertFilesEqual(t testing.TB, tor *Torrent, want []byte) {
	r := tor.NewReader()
	defer r.Close()
	got, err := io.ReadAll(r)
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.IsTrue(bytes.Equal(got, want)))
}

// A web seed and peers download one Torrent together without the web seed being asked for more
// than a request or so for each slice.
func TestRequestRunsMixedSourcesFewRequests(t *testing.T) {
	if testing.Short() {
		t.Skip("downloads 64 MiB at limited rates")
	}
	setRequestRuns(t, true)
	setWebseedSliceLen(t, mixedBenchSliceLen)
	const slices = mixedBenchLen / mixedBenchSliceLen
	seeders := newMixedBenchSeeders(t, 4, 4<<20)
	res := runMixedBench(t, mixedBenchOpts{seeders: seeders, webseedRate: 16 << 20})
	t.Logf("%+v", res)
	// The Client-wide plan makes about 60 here, most of them for less than 1 MiB.
	qt.Check(t, qt.IsTrue(res.httpReqs <= 2*slices), qt.Commentf("%v HTTP requests", res.httpReqs))
	qt.Check(t, qt.IsTrue(res.httpSmall <= 2), qt.Commentf("%v small HTTP requests", res.httpSmall))
	// Both kinds of source did real work.
	qt.Check(t, qt.IsTrue(res.wsUseful >= mixedBenchLen/4), qt.Commentf("web seed bytes %v", res.wsUseful))
	qt.Check(t, qt.IsTrue(res.peerUseful >= mixedBenchLen/4), qt.Commentf("peer bytes %v", res.peerUseful))
	// What the web seed sent and wasn't used isn't checked. It's mostly what was in flight when a
	// run's response was cut short where the peers had got to, and that depends on the socket
	// buffers and on how fast this machine reads: 0.3 MiB on Linux, 4.8 MiB on a macOS CI runner.
	t.Logf("web seed sent %v bytes, %v were used", res.httpServed, res.wsUseful)
}

// A web seed that is faster than a reader waits for it with the response open, instead of ending
// the response and making a new request each time the reader moves.
func TestRequestRunsPacedReaderKeepsResponsesOpen(t *testing.T) {
	if testing.Short() {
		t.Skip("streams 64 MiB at a limited rate")
	}
	setRequestRuns(t, true)
	setWebseedSliceLen(t, mixedBenchSliceLen)
	const slices = mixedBenchLen / mixedBenchSliceLen
	res := runMixedBench(t, mixedBenchOpts{webseedRate: 64 << 20, stream: true, pace: 24 << 20})
	t.Logf("%+v", res)
	qt.Check(t, qt.IsTrue(res.httpReqs <= slices+2), qt.Commentf("%v HTTP requests", res.httpReqs))
	qt.Check(t, qt.Equals(res.httpSmall, 0))
	// The Torrent didn't run ahead of what the reader asked for.
	qt.Check(t, qt.IsTrue(res.ahead <= 2*mixedBenchPieceLen), qt.Commentf("%v bytes ahead", res.ahead))
	qt.Check(t, qt.IsTrue(res.httpServed-res.wsUseful <= 1<<20),
		qt.Commentf("web seed sent %v, %v was used", res.httpServed, res.wsUseful))
}

// Serves the scheduler benchmark's torrents at a total rate.
func newThrottledTorrentsServer(ts []wsBenchTorrent, bytesPerSec int) (srv *httptest.Server, requests *atomic.Int64) {
	byPath := make(map[string][]byte, len(ts))
	for _, t := range ts {
		byPath["/"+t.name+"/data.bin"] = t.data
	}
	limiter := rate.NewLimiter(rate.Limit(bytesPerSec), 16<<10)
	requests = new(atomic.Int64)
	var served atomic.Int64
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, ok := byPath[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		requests.Add(1)
		http.ServeContent(
			throttledResponseWriter{w, r.Context(), limiter, &served},
			r, "data.bin", time.Time{}, bytes.NewReader(data))
	}))
	return
}

// When a host's request slots are all busy with background downloading, a reader on another
// Torrent gets one straight away, and the background download carries on afterwards.
func TestRequestRunsReaderPreemptsFullHost(t *testing.T) {
	setRequestRuns(t, true)
	setWebseedSliceLen(t, wsBenchTorrentLen)
	wasConcurrency := webseedHostRequestConcurrency
	webseedHostRequestConcurrency = 1
	defer func() { webseedHostRequestConcurrency = wasConcurrency }()

	ts := wsBenchGetTorrents(2)
	// Each torrent takes 2 seconds by itself.
	srv, requests := newThrottledTorrentsServer(ts, wsBenchTorrentLen/2)
	defer srv.Close()
	dir, err := os.MkdirTemp("", "runs-preempt")
	qt.Assert(t, qt.IsNil(err))
	defer os.RemoveAll(dir)
	cfg := TestingConfig(t)
	cfg.DataDir = dir
	cfg.NoUpload = true
	cfg.DisableTCP = true
	cfg.DisableUTP = true
	cfg.DefaultStorage = storage.NewFile(dir)
	cl, err := NewClient(cfg)
	qt.Assert(t, qt.IsNil(err))
	defer cl.Close()
	add := func(bt wsBenchTorrent) *Torrent {
		tor, _, err := cl.AddTorrentSpec(&TorrentSpec{
			AddTorrentOpts: AddTorrentOpts{InfoHash: bt.mi.HashInfoBytes(), InfoBytes: bt.mi.InfoBytes},
			Webseeds:       []string{srv.URL + "/"},
		})
		qt.Assert(t, qt.IsNil(err))
		return tor
	}
	background := add(ts[0])
	background.DownloadAll()
	// Let it take the slot.
	for requests.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	urgent := add(ts[1])
	r := urgent.NewReader()
	defer r.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	first := make([]byte, wsBenchPieceLen)
	_, err = io.ReadFull(missinggoContextReader{r, ctx}, first)
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.IsTrue(bytes.Equal(first, ts[1].data[:len(first)])))
	// It didn't wait for the background torrent to finish.
	qt.Check(t, qt.IsTrue(background.BytesMissing() > 0))
	r.Close()

	// The background torrent gets the slot back and finishes.
	select {
	case <-background.Complete().On():
	case <-ctx.Done():
		t.Fatal("background torrent didn't finish")
	}
	assertFilesEqual(t, background, ts[0].data)
	// Three requests is the least this can take: background, urgent, and background again.
	qt.Check(t, qt.IsTrue(requests.Load() <= 5), qt.Commentf("%v HTTP requests", requests.Load()))
}

type missinggoContextReader struct {
	r   Reader
	ctx context.Context
}

func (me missinggoContextReader) Read(b []byte) (int, error) {
	return me.r.ReadContext(me.ctx, b)
}

// Filling one peer's request pipeline from empty, with the per-peer candidate heap and with the
// runs scheduler's walk. held is how many chunks at the front of the piece order another peer
// already has requested. It has to leave some of the first 64 MiB, which is all that is
// requestable at once with the default ClientConfig.MaxUnverifiedBytes.
func BenchmarkFillRequestPipeline(b *testing.B) {
	const (
		numPieces = 10_000
		pipeline  = 128
	)
	for _, held := range []int{0, 2048} {
		for _, sched := range []string{"master", "runs"} {
			b.Run(fmt.Sprintf("held=%d/sched=%s", held, sched), func(b *testing.B) {
				tor, peer := newRunsTestTorrentOfPieces(b, numPieces)
				cl := tor.cl
				cl.lock()
				defer cl.unlock()
				// The holder keeps what it has: nothing is old enough to steal.
				cl.config.StealRequestGrace = time.Hour
				holder := cl.newConnection(nil, newConnectionOpts{network: "test"})
				holder.setTorrent(tor)
				for r := range RequestIndex(held) {
					holder.wireState.SentRequest(tor.requestIndexToRequest(r))
					holder.requestIndexes().Requests.Add(r)
					tor.requestState[r] = requestState{peer: weak.Make(holder), when: time.Now()}
				}
				b.ReportAllocs()
				for b.Loop() {
					peer.peakRequests = pipeline / 2
					if sched == "runs" {
						peer.fillRequests()
					} else {
						peer.applyRequestState(peer.getDesiredRequestState())
					}
					got := peerRequests(peer)
					if len(got) != pipeline {
						b.Fatalf("%v requests", len(got))
					}
					for _, r := range got {
						tor.cancelRequest(r)
					}
					peer.requestIndexes().Cancelled.Clear()
					peer.messageWriter.mu.Lock()
					peer.messageWriter.writeBuffer.Reset()
					peer.messageWriter.mu.Unlock()
				}
				// Take the holder's made-up requests away again, for the Client to close.
				for r := range RequestIndex(held) {
					delete(tor.requestState, r)
					holder.requestIndexes().Requests.CheckedRemove(r)
				}
				runtime.KeepAlive(holder)
			})
		}
	}
}
