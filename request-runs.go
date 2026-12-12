package torrent

import (
	"cmp"
	"maps"
	"os"
	"slices"
	"sort"
	"time"

	g "github.com/anacrolix/generics"
	"github.com/anacrolix/missinggo/v2/panicif"

	requestStrategy "github.com/anacrolix/torrent/internal/request-strategy"
	"github.com/anacrolix/torrent/metainfo"
	typedRoaring "github.com/anacrolix/torrent/typed-roaring"
)

/*
The runs scheduler: one way to hand out chunks to web seeds and peers alike.

  - Every chunk has at most one owner. A peer owns the chunks it has requested
    (Torrent.requestState). A web seed owns runs: an HTTP response being read from next, whose
    territory [next, end) nothing else asks for. Torrent.webseedRuns orders the runs.
  - Sources pull work when they have room, in the piece request order: a peer when its request
    pipeline runs low, a web seed when its host has a request slot.
  - A web seed run starts at the first wanted chunk nobody owns, and reads to the end of its slice.
    A run that isn't for a reader asks only for the stretch that is wanted, so the response ends
    by itself.
  - A peer takes chunks nobody owns first. With room left over, it takes chunks out of a run only
    if it would deliver them before the run gets to them. It takes them from the far end of the
    run with the most left to do, so a run and the peers meet once, and a response is cut short at
    most once. Chunks a reader is waiting on are taken nearest first instead, and only those the
    run is more than webseedRunMinDuration from, so a response is worth at least that much reading
    before it's cut short.
  - A run that catches up with the reader it's for stops reading and keeps its response open,
    until the reader wants more or webseedRunParkDuration passes.
  - Hosts have a fixed number of request slots. Web seeds that want one wait on the host, and the
    one with the highest priority piece gets the next free slot, across Torrents. A waiter that
    outranks a running request preempts it.

There is no plan to rebuild. Peers look only at their own Torrent's piece request order. Web seeds
look at theirs when something changes for them, to note where they could start
(Client.lookUpRunStarts), and are handed slots from that until it runs out.
*/

// Whether new Clients use the runs scheduler in place of the Client-wide web seed plan and the
// per-peer request heap. A prototype switch, so both can be compared in one binary.
var useRequestRuns = os.Getenv("TORRENT_REQUEST_RUNS") != ""

var (
	// Peers don't take a reader's chunks out of a run that will reach them within this long.
	webseedRunMinDuration = initDurationFromEnv("TORRENT_WEBSEED_RUN_MIN_DURATION", 500*time.Millisecond)
	// A run may start on a chunk a peer has had requested for this long without delivering it.
	webseedRunTakeoverAge = initDurationFromEnv("TORRENT_WEBSEED_RUN_TAKEOVER_AGE", 2*time.Second)
	// A run that has caught up with what a reader wants waits this long for the reader to want
	// more, before giving up its response.
	webseedRunParkDuration = initDurationFromEnv("TORRENT_WEBSEED_RUN_PARK_DURATION", 10*time.Second)
)

// How much of a response a run reads through without wanting it, to get to something it does want,
// instead of making another request. More than webseed.MaxDiscardBytes, because the alternative
// costs a round trip.
var webseedRunMaxSkipBytes = initUIntFromEnv[uint64]("TORRENT_WEBSEED_RUN_MAX_SKIP_BYTES", 256<<10, 64)

func (t *Torrent) webseedRunMaxSkip() RequestIndex {
	return RequestIndex(intCeilDiv(webseedRunMaxSkipBytes, t.chunkSize.Uint64()))
}

const (
	// How a run's speed is assumed until it's measured.
	webseedRunDefaultBytesPerSec = 1 << 20
	webseedRunRateWindow         = 500 * time.Millisecond
)

// How fast a run is being read.
type runRate struct {
	markAt   time.Time
	markNext RequestIndex
	// Chunks per second over the last complete window.
	perSec   float64
	measured bool
}

func (wr *webseedRequest) noteProgress(now time.Time) {
	elapsed := now.Sub(wr.rate.markAt)
	if elapsed < webseedRunRateWindow {
		return
	}
	wr.rate.perSec = float64(wr.next-wr.rate.markNext) / elapsed.Seconds()
	wr.rate.measured = true
	wr.ws.runChunksPerSec = wr.rate.perSec
	wr.rate.markAt = now
	wr.rate.markNext = wr.next
}

// Chunks per second. Falls toward zero for a run that has stopped making progress.
func (wr *webseedRequest) chunksPerSec(now time.Time, chunkSize int64) float64 {
	elapsed := now.Sub(wr.rate.markAt)
	if wr.parked && wr.rate.measured {
		// Not reading by choice. It will be as fast as it was.
		return wr.rate.perSec
	}
	if elapsed >= 2*webseedRunRateWindow {
		return float64(wr.next-wr.rate.markNext) / elapsed.Seconds()
	}
	if wr.rate.measured {
		return wr.rate.perSec
	}
	return wr.ws.expectedRunChunksPerSec()
}

// How fast a new run is expected to go: as fast as the web seed's runs last went.
func (ws *WebSeed) expectedRunChunksPerSec() float64 {
	if ws.runChunksPerSec > 0 {
		return ws.runChunksPerSec
	}
	return float64(webseedRunDefaultBytesPerSec) / float64(ws.t.chunkSize)
}

// Whether the run is expected to be reading r within d.
func (wr *webseedRequest) reaches(r RequestIndex, d time.Duration, now time.Time, chunkSize int64) bool {
	if r <= wr.next {
		return true
	}
	return float64(r-wr.next) < wr.chunksPerSec(now, chunkSize)*d.Seconds()
}

// The run whose territory includes r, or nil.
func (t *Torrent) webseedRunAt(r RequestIndex) *webseedRequest {
	runs := t.webseedRuns
	i := sort.Search(len(runs), func(i int) bool { return runs[i].end > r })
	if i < len(runs) && runs[i].next <= r {
		return runs[i]
	}
	return nil
}

func (t *Torrent) insertWebseedRun(wr *webseedRequest) {
	i := sort.Search(len(t.webseedRuns), func(i int) bool { return t.webseedRuns[i].next > wr.next })
	t.webseedRuns = slices.Insert(t.webseedRuns, i, wr)
}

// Where a run starting at begin has to stop: the end of its slice, or the next run.
func (t *Torrent) webseedRunLimit(begin RequestIndex) RequestIndex {
	limit := t.endRequestForAlignedWebseedResponse(t.requestIndexToWebseedSliceIndex(begin))
	runs := t.webseedRuns
	i := sort.Search(len(runs), func(i int) bool { return runs[i].next > begin })
	if i < len(runs) {
		limit = min(limit, runs[i].next)
	}
	// With v2 a short piece can sit between full ones, leaving request indexes after it that map
	// to no chunk. A response is read chunk after chunk, so it can't cross them.
	chunksPerPiece := t.chunksPerRegularPiece()
	for piece := t.pieceIndexOfRequestIndex(begin); ; piece++ {
		pieceBegin := t.pieceRequestIndexBegin(piece)
		if pieceBegin >= limit {
			return limit
		}
		if n := t.pieceNumChunks(piece); n < chunksPerPiece {
			return min(limit, pieceBegin+n)
		}
	}
}

// Whether the chunk is wanted right now: it's missing, and its piece has a priority.
// wantReceiveChunk is only whether it would be accepted.
func (t *Torrent) wantChunkNow(r RequestIndex) bool {
	return t._pendingPieces.Contains(t.pieceIndexOfRequestIndex(r)) && t.wantReceiveChunk(r)
}

// How far wanted chunks go from begin, reading through gaps a response is allowed to discard.
// Returns begin if there's nothing wanted that close.
func (t *Torrent) wantedExtent(begin, limit, maxSkip RequestIndex) RequestIndex {
	end := begin
	for r := begin; r < limit && r-end <= maxSkip; r++ {
		if t.wantChunkNow(r) {
			end = r + 1
		}
	}
	return end
}

// Gives up the run's territory, so its chunks are anyone's. The request keeps its host slot until
// it's deleted.
func (ws *WebSeed) releaseRun(wr *webseedRequest) {
	if wr.released {
		return
	}
	wr.released = true
	t := ws.t
	i := slices.Index(t.webseedRuns, wr)
	panicif.LessThan(i, 0)
	t.webseedRuns = slices.Delete(t.webseedRuns, i, i+1)
	if wr.next < wr.end {
		t.updateRequestsOfConnsLowOnRequests("web seed run released")
	}
}

// Whether a run should keep reading its response after a chunk. Extends the territory over what's
// still wanted when the run reaches the end of it.
func (ws *WebSeed) runContinues(wr *webseedRequest) bool {
	t := ws.t
	limit := wr.httpEnd
	if i := slices.Index(t.webseedRuns, wr); i+1 < len(t.webseedRuns) {
		limit = min(limit, t.webseedRuns[i+1].next)
	}
	if wr.next >= limit {
		return false
	}
	maxSkip := t.webseedRunMaxSkip()
	if wr.next >= wr.end {
		// Peers pulled the end back to here. Whatever they haven't delivered by now, the response
		// is about to.
		wr.end = t.wantedExtent(wr.next, limit, maxSkip)
	}
	wr.end = min(wr.end, limit)
	for r := wr.next; r < wr.end && r <= wr.next+maxSkip; r++ {
		if t.wantChunkNow(r) {
			return true
		}
	}
	return false
}

// Whether a reader could come to want the chunks after a run that has nothing to read right now.
func (ws *WebSeed) runWorthParking(wr *webseedRequest) bool {
	t := ws.t
	if !wr.forReader || wr.next >= wr.httpEnd || webseedRunParkDuration <= 0 {
		return false
	}
	// Otherwise somebody else has what's next, or it's done. A parked run gives up its host slot
	// to another reader that needs it, see preemptWebseedRuns.
	return t.pieceNotYetWanted(t.pieceIndexOfRequestIndex(wr.next))
}

// Stops reading the response until a reader wants what's next in it, instead of giving the
// response up and asking again when the reader catches up. Called with the Client lock, which is
// released while waiting. Returns false if the run should end.
func (ws *WebSeed) parkRun(wr *webseedRequest) bool {
	if !ws.runWorthParking(wr) {
		return false
	}
	deadline := time.NewTimer(webseedRunParkDuration)
	defer deadline.Stop()
	locker := ws.cl.locker()
	wr.parked = true
	defer func() { wr.parked = false }()
	for {
		// Keep the rest of the response's range, so nothing else starts on it.
		wr.end = wr.httpEnd
		locker.Unlock()
		timedOut := false
		select {
		case <-wr.wake:
		case <-deadline.C:
			timedOut = true
		case <-wr.request.Context().Done():
		}
		locker.Lock()
		if wr.request.Context().Err() != nil {
			// Cancelled or closed. The next read finds out.
			return true
		}
		if ws.runContinues(wr) {
			wr.resumed = true
			wr.rate.markAt = time.Now()
			wr.rate.markNext = wr.next
			return true
		}
		if timedOut || !ws.runWorthParking(wr) {
			return false
		}
	}
}

// A piece that isn't complete, and isn't wanted only because nothing has asked for it.
func (t *Torrent) pieceNotYetWanted(i pieceIndex) bool {
	if t.pieceComplete(i) || t.hashingPiece(i) || t.pieceQueuedForHash(i) {
		return false
	}
	return t.piece(i).purePriority() == PiecePriorityNone
}

// Somewhere a web seed could start a run.
type runStart struct {
	begin RequestIndex
	prio  PiecePriority
}

// Whether the web seed could do anything at all.
func (ws *WebSeed) canRun() bool {
	t := ws.t
	return t.haveInfo() && t.storage != nil && !t.closed.IsSet() && !ws.closed.IsSet() &&
		!t.dataDownloadDisallowed.IsSet() && !ws.suspended()
}

// Whether a run could start on the chunk right now. blocked is whether a reader is blocked on it.
func (ws *WebSeed) canStartRunAt(r RequestIndex, blocked bool, now time.Time) bool {
	t := ws.t
	if run := t.webseedRunAt(r); run != nil {
		// Only worth another request if a reader is blocked on the chunk, and the run that has it
		// is a while off.
		if !blocked || run.reaches(r, webseedRunMinDuration, now, int64(t.chunkSize)) {
			return false
		}
	}
	if peerRequest, requested := t.requestState[r]; requested && now.Sub(peerRequest.when) < webseedRunTakeoverAge {
		return false
	}
	return true
}

// Notes the first chunk of the piece that the web seed could start a run on, unless it already has
// somewhere to start in that slice: a run goes on to the end of its slice.
func (ws *WebSeed) lookForRunStart(
	pieceIndex int,
	state requestStrategy.PieceRequestOrderState,
	now time.Time,
	it *typedRoaring.Iterator[RequestIndex],
) {
	t := ws.t
	if !ws.hasPiece(pieceIndex) {
		return
	}
	pieceBegin := t.pieceRequestIndexBegin(pieceIndex)
	pieceEnd := pieceBegin + t.pieceNumChunks(pieceIndex)
	blocked := state.Priority == PiecePriorityNow
	if run := t.webseedRunAt(pieceBegin); run != nil && run.end >= pieceEnd && !blocked {
		return
	}
	slice := t.requestIndexToWebseedSliceIndex(pieceBegin)
	for _, start := range ws.waitStarts {
		if t.requestIndexToWebseedSliceIndex(start.begin) == slice {
			return
		}
	}
	found := false
	t.iterUndirtiedRequestIndexesInPiece(it, pieceIndex, func(r RequestIndex) {
		if found || !ws.canStartRunAt(r, blocked, now) {
			return
		}
		found = true
		ws.waitStarts = append(ws.waitStarts, runStart{r, state.Priority})
	})
}

// Finds where the waiting web seeds that need it could start runs, best first. This is the only
// place web seeds look at the piece request order, and each order is walked once however many of
// its web seeds are asking.
func (cl *Client) lookUpRunStarts(now time.Time) {
	var orders map[clientPieceRequestOrderKeySumType]int
	for _, waiters := range cl.webseedWaiters {
		for ws := range waiters {
			if !ws.waitLookUp {
				continue
			}
			ws.waitStarts = ws.waitStarts[:0]
			ws.waitLookedUp = cl.webseedPumps
			if !ws.canRun() {
				ws.waitLookUp = false
				continue
			}
			g.MakeMapIfNil(&orders)
			orders[ws.t.clientPieceRequestOrderKey()]++
		}
	}
	var it typedRoaring.Iterator[RequestIndex]
	for key, left := range orders {
		cl.getRequestablePieces(key, func(ih metainfo.Hash, pieceIndex int, state requestStrategy.PieceRequestOrderState) bool {
			for _, ws := range cl.torrentsByShortHash[ih].webSeeds {
				if !ws.waitLookUp {
					continue
				}
				ws.lookForRunStart(pieceIndex, state, now, &it)
				if len(ws.waitStarts) >= webseedHostRequestConcurrency {
					// As many as its host could ever start.
					ws.waitLookUp = false
					left--
				}
			}
			return left > 0
		})
	}
	for _, waiters := range cl.webseedWaiters {
		for ws := range waiters {
			ws.waitLookUp = false
		}
	}
}

// Starts a run at begin.
func (ws *WebSeed) startRun(begin RequestIndex, prio PiecePriority, now time.Time) {
	t := ws.t
	end := t.webseedRunLimit(begin)
	forReader := prio >= PiecePriorityReadahead
	if !forReader && shortenWebseedRequests {
		// Nothing suggests more of the slice will be wanted later, so ask for only what is, and
		// let the response finish instead of being cut short. A reader is expected to move on to
		// what follows.
		end = t.wantedExtent(begin, end, t.webseedRunMaxSkip())
	}
	panicif.LessThanOrEqual(end, begin)
	if over := t.webseedRunAt(begin); over != nil {
		over.end = begin
	}
	wr := ws.spawnRequest(begin, end, ws.slogger())
	wr.forReader = forReader
}

func (ws *WebSeed) stopWaiting() {
	if !ws.waiting {
		return
	}
	ws.waiting = false
	ws.waitLookUp = false
	ws.waitStarts = ws.waitStarts[:0]
	waiters := ws.cl.webseedWaiters[ws.hostKey]
	delete(waiters, ws)
	if len(waiters) == 0 {
		delete(ws.cl.webseedWaiters, ws.hostKey)
	}
}

// Something changed that might let the web seed start a run. Slots are given out from the Client's
// web seed timer, once whatever is changing things has finished, like the Client-wide plan was.
func (ws *WebSeed) wantRun(reason updateRequestReason) {
	cl := ws.cl
	cl.assertExclusive()
	if ws.closed.IsSet() {
		return
	}
	ws.setWaiting()
	// Runs waiting for a reader to catch up.
	for wr := range ws.activeRequests {
		wr.unpark()
	}
	cl.scheduleImmediateWebseedRequestUpdate(reason)
}

// Puts the web seed among those waiting for a slot on its host, to have where it could start
// looked up afresh.
func (ws *WebSeed) setWaiting() {
	cl := ws.cl
	if !ws.waiting {
		ws.waiting = true
		ws.waitSince = time.Now()
		g.MakeMapIfNil(&cl.webseedWaiters)
		waiters := cl.webseedWaiters[ws.hostKey]
		g.MakeMapIfNil(&waiters)
		waiters[ws] = struct{}{}
		cl.webseedWaiters[ws.hostKey] = waiters
	}
	ws.waitLookUp = true
}

// A request slot on the web seed's host came free.
func (ws *WebSeed) requestEnded() {
	cl := ws.cl
	if cl.webseedHostLowOnRequests(ws.hostKey) {
		// What a Torrent may ask for can depend on other Torrents: those it shares storage
		// capacity with count toward the same limits. Nothing tells a web seed that it could start
		// again because another Torrent got somewhere, so when a host has slots going spare, look
		// at them all. This is when the Client-wide plan was redone.
		cl.webseedLookUpAll = true
	}
	cl.scheduleImmediateWebseedRequestUpdate("web seed request ended")
}

// The runs scheduler's Client.updateWebseedRequests: gives free request slots to the web seeds
// waiting for them.
func (cl *Client) pumpWebseeds(reason updateRequestReason) {
	cl.assertExclusive()
	cl.webseedPumps++
	if reason == "timer" || cl.webseedLookUpAll {
		// The timer is the safety net.
		cl.webseedLookUpAll = false
		for t := range cl.torrents {
			for _, ws := range t.webSeeds {
				ws.setWaiting()
			}
		}
	}
	now := time.Now()
	cl.lookUpRunStarts(now)
	for _, host := range slices.Collect(maps.Keys(cl.webseedWaiters)) {
		cl.pumpWebseedHost(host, now)
	}
}

// Which of two waiting web seeds gets a slot first.
func (ws *WebSeed) waitsBefore(other *WebSeed) bool {
	return cmp.Or(
		-cmp.Compare(ws.waitStarts[0].prio, other.waitStarts[0].prio),
		// Torrents with peers have another way to get their data.
		cmp.Compare(len(ws.t.conns), len(other.t.conns)),
		ws.waitSince.Compare(other.waitSince),
	) < 0
}

// Drops the places to start that something else got to first. Returns whether any were.
func (ws *WebSeed) dropTakenStarts(now time.Time) (dropped bool) {
	t := ws.t
	if !ws.canRun() {
		ws.waitStarts = ws.waitStarts[:0]
		return false
	}
	for len(ws.waitStarts) > 0 {
		start := ws.waitStarts[0]
		if t.wantChunkNow(start.begin) && ws.canStartRunAt(start.begin, start.prio == PiecePriorityNow, now) {
			break
		}
		ws.waitStarts = slices.Delete(ws.waitStarts, 0, 1)
		dropped = true
	}
	return
}

// Gives free request slots on a host to the web seeds waiting for them, best first.
func (cl *Client) pumpWebseedHost(host webseedHostKeyHandle, now time.Time) {
	for {
		var best *WebSeed
		for ws := range cl.webseedWaiters[host] {
			if len(ws.waitStarts) == 0 {
				ws.stopWaiting()
				continue
			}
			if best == nil || ws.waitsBefore(best) {
				best = ws
			}
		}
		if best == nil {
			return
		}
		// It was ranked on what it found when it looked. Check that's still there.
		dropped := best.dropTakenStarts(now)
		if len(best.waitStarts) == 0 && dropped && best.waitLookedUp != cl.webseedPumps {
			// There may be something else for it.
			best.waitLookUp = true
			cl.lookUpRunStarts(now)
		}
		if dropped || len(best.waitStarts) == 0 {
			continue
		}
		if !cl.underWebSeedHttpRequestLimit(host) {
			cl.preemptWebseedRuns(host, best)
			return
		}
		start := best.waitStarts[0]
		best.waitStarts = slices.Delete(best.waitStarts, 0, 1)
		best.startRun(start.begin, start.prio, now)
		best.waitSince = now
	}
}

// Cancels the least wanted requests on a full host, one for each run the waiter would start that
// is for something wanted more.
func (cl *Client) preemptWebseedRuns(host webseedHostKeyHandle, waiter *WebSeed) {
	type victim struct {
		wr   *webseedRequest
		ws   *WebSeed
		prio PiecePriority
	}
	var (
		victims []victim
		// Slots that are already on their way.
		coming int
	)
	for wr, ws := range cl.webseedHostRequests[host] {
		if wr.cancelled.Load() || wr.next >= wr.httpEnd {
			coming++
			continue
		}
		prio := ws.t.piece(ws.t.pieceIndexOfRequestIndex(wr.next)).effectivePriority()
		if wr.parked {
			// Waiting for its reader to want more. It gives way to another reader, but not to
			// background downloading: that would cost the reader a new request each time it
			// moved.
			prio = PiecePriorityHigh
		}
		victims = append(victims, victim{wr, ws, prio})
	}
	slices.SortFunc(victims, func(a, b victim) int { return cmp.Compare(a.prio, b.prio) })
	for i, start := range waiter.waitStarts {
		if i < coming {
			continue
		}
		if len(victims) == 0 || victims[0].prio >= start.prio {
			return
		}
		v := victims[0]
		victims = victims[1:]
		v.ws.releaseRun(v.wr)
		v.wr.Cancel("preempted", v.ws.t)
	}
}

func (wr *webseedRequest) unpark() {
	if !wr.parked {
		return
	}
	select {
	case wr.wake <- struct{}{}:
	default:
	}
}

// How long until the peer would deliver chunks it requested now, after extra others.
func (p *PeerConn) deliveryTime(extra int) time.Duration {
	rate := p.downloadRate()
	if rate <= 0 {
		// Nothing to go on yet. Its pipeline is short until it has delivered something.
		return 0
	}
	chunks := float64(p.uncancelledRequests()) + float64(extra)
	return time.Duration(chunks * float64(p.t.chunkSize) / rate * float64(time.Second))
}

// Whether the peer can be asked for r right now, other than r being someone else's.
func (p *PeerConn) canRequestNow(r RequestIndex) bool {
	t := p.t
	if !t.wantChunkNow(r) {
		return false
	}
	pi := t.pieceIndexOfRequestIndex(r)
	if !p.peerHasPiece(pi) {
		return false
	}
	if p.wireState.PeerChoking() && !p.wireState.PeerAllowedFast().Contains(pi) {
		return false
	}
	cur := p.requestIndexes()
	return !cur.Requests.Contains(r) && !cur.Cancelled.Contains(r)
}

// The runs scheduler's PeerConn.updateRequests: fill the request pipeline from the piece request
// order.
func (p *PeerConn) fillRequests() {
	t := p.t
	cur := p.requestIndexes()
	picks := t.requestIndexes[:0]
	var (
		steals     []RequestIndex
		interested bool
		// Whether every piece was looked at, so interested is the whole answer.
		walkedAll = true
	)
	room := max(0, p.nominalMaxRequests()-maxRequests(cur.Requests.GetCardinality()+cur.Cancelled.GetCardinality()))
	usable := t.haveInfo() && !t.closed.IsSet() && !t.dataDownloadDisallowed.Bool() && t.storage != nil
	now := time.Now()
	chunkSize := int64(t.chunkSize)
	if usable {
		var it typedRoaring.Iterator[RequestIndex]
		choked := p.wireState.PeerChoking()
		t.getRequestablePieces(func(ih metainfo.Hash, pieceIndex int, state requestStrategy.PieceRequestOrderState) bool {
			if ih != *t.canonicalShortInfohash() || !p.peerHasPiece(pieceIndex) {
				return true
			}
			allowedFast := p.wireState.PeerAllowedFast().Contains(pieceIndex)
			forReader := state.Priority >= PiecePriorityReadahead
			blocked := state.Priority == PiecePriorityNow
			pieceBegin := t.pieceRequestIndexBegin(pieceIndex)
			pieceEnd := pieceBegin + t.pieceNumChunks(pieceIndex)
			if run := t.webseedRunAt(pieceBegin); run != nil && run.end >= pieceEnd && !forReader {
				// The whole piece is a web seed's.
				if !allowedFast {
					interested = true
				}
				return true
			}
			t.iterUndirtiedRequestIndexesInPiece(&it, pieceIndex, func(r RequestIndex) {
				if !allowedFast {
					interested = true
					if choked && !cur.Requests.Contains(r) {
						return
					}
				}
				if len(picks) >= room || cur.Requests.Contains(r) || cur.Cancelled.Contains(r) {
					return
				}
				if _, requested := t.requestState[r]; requested {
					if len(steals) < room {
						steals = append(steals, r)
					}
					return
				}
				if run := t.webseedRunAt(r); run != nil {
					eta := p.deliveryTime(len(picks))
					switch {
					case !forReader:
						// Taken from the far end, after everything free. See nibbleRuns.
						return
					case blocked:
						// A reader is blocked on this: whoever would be first. Until the run
						// has delivered something, that isn't known to be the run.
						if run.next != run.begin && run.reaches(r, eta, now, chunkSize) {
							return
						}
					case run.reaches(r, max(webseedRunMinDuration, eta), now, chunkSize):
						return
					}
				}
				picks = append(picks, r)
			})
			if len(picks) >= room {
				walkedAll = false
				return false
			}
			return true
		})
	}
	if !interested && !walkedAll {
		interested = p.wireState.Interested()
	}
	// Make interest sticky.
	if !interested && p.wireState.Interested() && !p.allowSendNotInterested() {
		interested = true
	}
	if !p.setInterested(interested) {
		return
	}
	// Requests aren't added on a reject, see applyRequestState.
	if !usable || p.needRequestUpdate == peerUpdateRequestsRemoteRejectReason {
		p.peakRequests = 0
		return
	}
	added := 0
	for _, r := range picks {
		panicif.False(p.mustRequest(r))
		added++
	}
	t.cacheNextRequestIndexesForReuse(picks)
	// Nothing free is left. Take from the far end of web seed runs.
	added += p.nibbleRuns(room-added, now)
	// Then from other peers.
	if p.needRequestUpdate != peerUpdateRequestsPeerCancelReason {
		for _, r := range steals {
			if added >= room {
				break
			}
			if !p.canRequestNow(r) {
				continue
			}
			if existing := t.requestingPeer(r); existing != nil {
				if !p.mayStealFrom(existing, r) {
					continue
				}
				t.cancelRequest(r)
			}
			panicif.False(p.mustRequest(r))
			added++
		}
	}
	p.peakRequests = added
}

// Whether the piece has a priority readers give: something is waiting on it in order.
func (t *Torrent) pieceWantedByReader(i pieceIndex) bool {
	return t.piece(i).purePriority() >= PiecePriorityReadahead
}

// The rule applyRequestState steals by.
func (p *PeerConn) mayStealFrom(existing *PeerConn, r RequestIndex) bool {
	// Don't steal from the poor.
	diff := int64(p.requestIndexes().Requests.GetCardinality()) + 1 - (int64(existing.uncancelledRequests()) - 1)
	if diff > 1 || (diff == 1 && !p.lastUsefulChunkReceived.After(existing.lastUsefulChunkReceived)) {
		return false
	}
	return p.t.stealRequestGraceElapsed(r)
}

// Requests up to room chunks from the far ends of web seed runs, pulling the runs' ends back.
// Returns how many were requested.
func (p *PeerConn) nibbleRuns(room int, now time.Time) (added int) {
	t := p.t
	if len(t.webseedRuns) == 0 {
		return
	}
	// Scratch space past what fillRequests is done with.
	picks := t.requestIndexes[:0]
	defer func() { t.cacheNextRequestIndexesForReuse(picks) }()
	chunkSize := int64(t.chunkSize)
	chunksPerPiece := t.chunksPerRegularPiece()
	var tried map[*webseedRequest]struct{}
	for added < room {
		want := RequestIndex(room - added)
		eta := p.deliveryTime(int(want))
		// The run with the most left to do that has something to spare.
		var (
			best      *webseedRequest
			bestBegin RequestIndex
		)
		for _, run := range t.webseedRuns {
			if _, ok := tried[run]; ok {
				continue
			}
			if best != nil && run.end-run.next <= best.end-best.next {
				continue
			}
			// What the run reads before this peer would deliver is the run's, and the chunk it's
			// reading always is.
			begin := run.next + 1 + RequestIndex(run.chunksPerSec(now, chunkSize)*eta.Seconds())
			if run.end > want {
				begin = max(begin, run.end-want)
			}
			// Whole pieces where there are any, so the run and the peer don't share one.
			if aligned := (begin + chunksPerPiece - 1) / chunksPerPiece * chunksPerPiece; aligned < run.end {
				begin = aligned
			}
			if begin >= run.end {
				continue
			}
			best, bestBegin = run, begin
		}
		if best == nil {
			break
		}
		picks = picks[:0]
		for r := bestBegin; r < best.end; r++ {
			if t.pieceWantedByReader(t.pieceIndexOfRequestIndex(r)) {
				// Those are taken nearest first, in fillRequests.
				picks = picks[:0]
				break
			}
			if _, requested := t.requestState[r]; requested || !p.canRequestNow(r) {
				continue
			}
			picks = append(picks, r)
		}
		took := len(picks)
		for _, r := range picks {
			panicif.False(p.mustRequest(r))
		}
		if took == 0 {
			// Nothing there this peer can ask for. Leave it with the run.
			g.MakeMapIfNil(&tried)
			tried[best] = struct{}{}
			continue
		}
		best.end = bestBegin
		added += took
	}
	return
}
