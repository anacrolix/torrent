package torrent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"sync"
	"time"
	"weak"

	g "github.com/anacrolix/generics"
	analog "github.com/anacrolix/log"
	"github.com/anacrolix/missinggo/v2/panicif"
	"github.com/anacrolix/torrent/internal/amortize"
	"github.com/anacrolix/torrent/internal/extracmp"
	"github.com/anacrolix/torrent/internal/indexed"
	"github.com/anacrolix/torrent/internal/mytimer"
	"github.com/anacrolix/torrent/tracker"
	trHttp "github.com/anacrolix/torrent/tracker/http"
	"github.com/anacrolix/torrent/tracker/udp"
)

// Designed in a way to allow switching to an event model if required. If multiple slots are allowed
// per tracker it would be handled here. Currently, handles only regular trackers but let's see if
// we can get websocket trackers to use this too.
type regularTrackerAnnounceDispatcher struct {
	torrentClient *Client
	logger        *slog.Logger
	slow          amortize.Value

	trackerClients map[trackerAnnouncerKey]*trackerClientsValue
	// UDP trackers share a socket per network, rather than holding one each for the life of the
	// Client.
	udpSockets     map[string]*udp.Socket
	announceStates map[torrentTrackerAnnouncerKey]*announceState
	// Save torrents so we can fetch announce request fields even when the torrent Client has
	// dropped it. We should just prefer to remember the fields we need. Ideally this would map all
	// short infohash forms to the same value. We're using weak.Pointer because we need to clean it
	// up at some point, if this crashes I know to fix it.
	torrentForAnnounceRequests map[shortInfohash]weak.Pointer[Torrent]

	// Raw announce data keyed by announcer and short infohash.
	announceData indexed.Map[torrentTrackerAnnouncerKey, nextAnnounceInput]
	// Announcing sorted by url then priority.
	announceIndex indexed.Index[nextAnnounceRecord]
	// overdue, when, url, ih
	overdueIndex indexed.Index[nextAnnounceRecord]

	// url -> remaining next announce record + tracker (url) request concurrency
	trackerAnnounceHead indexed.Table[trackerAnnounceHeadRecord]
	// trackerAnnounceHead sorted by tracker requests, announce input, key...
	nextAnnounce indexed.Index[trackerAnnounceHeadRecord]

	infohashAnnouncing indexed.Map[shortInfohash, infohashConcurrency]
	trackerAnnouncing  indexed.Map[trackerAnnouncerKey, int]

	timer                      mytimer.Timer
	pendingTorrentInputUpdates map[*Torrent]struct{}

	// Finished announces wait here to be applied under the Client lock, all that are pending at
	// once. resultsDraining is set while some goroutine holds the Client lock to apply them.
	resultsMu       sync.Mutex
	results         []announceResult
	resultsDraining bool
}

// The outcome of one announce, as the attempter hands it back to be applied under the Client lock.
type announceResult struct {
	key    torrentTrackerAnnouncerKey
	logger *slog.Logger
	// nil when the torrent was GCed before the announce started.
	t         *Torrent
	tc        tracker.Client
	req       tracker.AnnounceRequest
	resp      tracker.AnnounceResponse
	err       error
	completed time.Time
}

type announceDataRow = indexed.Pair[torrentTrackerAnnouncerKey, nextAnnounceInput]

type trackerAnnounceHeadRecord struct {
	trackerRequests int // Count of active concurrent requests to a given tracker.
	nextAnnounceRecord
}

type trackerClientsValue struct {
	client tracker.Client
	//active int
}

// According to compareNextAnnounce, which is universal, and we only need to handle the non-zero
// value fields.
func nextAnnounceMinRecord() (ret nextAnnounceRecord) {
	ret.nextAnnounceInput = nextAnnounceInputMin()
	return
}

func nextAnnounceInputMin() (ret nextAnnounceInput) {
	ret.overdue = true
	ret.torrent.Ok = true
	ret.torrent.Value.NeedData = true
	ret.torrent.Value.WantPeers = true
	ret.AnnounceEvent = tracker.Started
	return
}

func (me *regularTrackerAnnounceDispatcher) init(client *Client) {
	me.torrentClient = client
	me.logger = client.slogger
	me.initTables()
	g.MakeMap(&me.pendingTorrentInputUpdates)
	me.initTimer()
	client.onClose = append(client.onClose, me.closeUdpSockets)
}

// Returns the shared socket for UDP trackers on the given network, creating it if necessary. The
// socket doesn't open a conn until it's used.
func (me *regularTrackerAnnounceDispatcher) udpSocket(network string, config *ClientConfig, logger *slog.Logger) *udp.Socket {
	if s, ok := me.udpSockets[network]; ok {
		return s
	}
	s := &udp.Socket{
		Network:      network,
		ListenPacket: config.TrackerListenPacket,
		Logger:       logger.With("udpTrackerNetwork", network),
	}
	g.MakeMapIfNil(&me.udpSockets)
	me.udpSockets[network] = s
	return s
}

func (me *regularTrackerAnnounceDispatcher) closeUdpSockets() {
	for _, s := range me.udpSockets {
		s.Close()
	}
}

func (me *regularTrackerAnnounceDispatcher) initTables() {
	me.announceData.InitEncoded(torrentTrackerAnnouncerKey.Compare, appendTorrentTrackerAnnouncerKey)
	me.announceData.SetMinRecord(torrentTrackerAnnouncerKey{})
	me.announceData.AddInsteadOf(
		func(old, new g.Option[announceDataRow]) g.Option[announceDataRow] {
			if new.Ok {
				new.Value.Right.overdue = new.Value.Right.When.Compare(time.Now()) <= 0
				new.Value.Right.infohashBusy = me.infohashBusy(new.Value.Left.ShortInfohash)
			}
			return new
		})
	// These are logic checks, and so are the first registered triggers.
	me.announceData.OnValueChange(func(key torrentTrackerAnnouncerKey, old, new g.Option[nextAnnounceInput]) {
		if !new.Ok {
			return
		}
		// This should be impossible now, we're updating overdue in the insteadOf.
		if new.Value.overdue && new.Value.When.After(time.Now()) && !new.Value.active {
			panic(fmt.Sprint(key, old, new))
		}
		// This is super pedantic, we're checking distinct root tables are synced with each other. In
		// this case there's a trigger in infohashAnnouncing to update all the corresponding infohashes
		// in announceData. Anytime announceData is changed, we check it's still up to date with
		// infohashAnnouncing.

		// Due to trigger chains that result in announceData being updated *for unrelated fields*,
		// the check occurred prematurely while updating announceData. The fix is to update all
		// indexes, then to do triggers. This is massive overkill for this project right now. TODO:
		// This is probably doable now.
		actual := new.Value.infohashBusy
		expected := me.infohashBusy(key.ShortInfohash)
		if actual != expected {
			me.logger.Debug(
				"announceData.infohashBusy doesn't match infohashAnnouncing",
				"key", key,
				"actual", actual,
				"expected", expected)
		}
	})
	me.announceIndex = indexed.NewFullMappedIndexEncoded(
		&me.announceData,
		announceIndexCompare,
		appendAnnounceIndexKey,
		nextAnnounceRecordFromPair,
		nextAnnounceMinRecord(),
	)
	me.overdueIndex = indexed.NewFullMappedIndexEncoded(
		&me.announceData,
		overdueIndexCompare,
		appendOverdueIndexKey,
		nextAnnounceRecordFromPair,
		func() (ret nextAnnounceRecord) {
			ret.overdue = true
			return
		}(),
	)
	me.trackerAnnounceHead.InitEncoded(
		func(a, b trackerAnnounceHeadRecord) int {
			return cmp.Compare(a.url, b.url)
		},
		func(b []byte, r trackerAnnounceHeadRecord) []byte {
			return append(b, r.url...)
		},
	)
	// Just empty url.
	me.trackerAnnounceHead.SetMinRecord(trackerAnnounceHeadRecord{})
	me.nextAnnounce = indexed.NewFullIndexEncoded(
		&me.trackerAnnounceHead,
		compareTrackerAnnounceHead,
		appendTrackerAnnounceHeadKey,
		func() (ret trackerAnnounceHeadRecord) {
			ret.nextAnnounceInput = nextAnnounceInputMin()
			return
		}(),
	)
	// After announce index changes (we need the ordering), update the next announce for each
	// tracker url.
	me.announceData.OnChange(func(old, new g.Option[indexed.Pair[torrentTrackerAnnouncerKey, nextAnnounceInput]]) {
		if old.Ok {
			me.updateTrackerAnnounceHead(old.Value.Left.url)
		}
		if new.Ok && (!old.Ok || old.Value.Left.url != new.Value.Left.url) {
			me.updateTrackerAnnounceHead(new.Value.Left.url)
		}
	})
	me.infohashAnnouncing.InitEncoded(shortInfohash.Compare, func(b []byte, ih shortInfohash) []byte {
		return append(b, ih[:]...)
	})
	me.infohashAnnouncing.OnValueChange(func(shortIh shortInfohash, old, new g.Option[infohashConcurrency]) {
		// Rows order on busy, not on the count, so a changed count alone reindexes nothing.
		busy := new.Value.count > 0
		if busy == (old.Value.count > 0) {
			return
		}
		start := me.announceData.MinRecord()
		start.Left.ShortInfohash = shortIh
		keys := make([]torrentTrackerAnnouncerKey, 0, len(me.trackerClients))
		for r := range indexed.IterClusteredWhere(
			me.announceData,
			start,
			func(p indexed.Pair[torrentTrackerAnnouncerKey, nextAnnounceInput]) bool {
				return p.Left.ShortInfohash == shortIh
			},
		) {
			// Busy only orders rows that are due and waiting. The rest are ordered by When, and
			// pick up busy in the insteadOf above whenever they change, at the latest when due.
			if r.Right.overdue && !r.Right.active && r.Right.infohashBusy != busy {
				keys = append(keys, r.Left)
			}
		}
		for _, key := range keys {
			panicif.False(me.announceData.Update(
				key,
				func(input nextAnnounceInput) nextAnnounceInput {
					input.infohashBusy = busy
					return input
				},
			).Exists)
		}
	})
	me.trackerAnnouncing.InitEncoded(cmp.Compare, func(b []byte, url trackerAnnouncerKey) []byte {
		return append(b, url...)
	})
	me.trackerAnnouncing.AddInsteadOf(func(old, new g.Option[indexed.Pair[trackerAnnouncerKey, int]]) g.Option[indexed.Pair[trackerAnnouncerKey, int]] {
		if new.UnwrapOrZeroValue().Right == 0 {
			new.SetNone()
		}
		return new
	})
	me.trackerAnnouncing.OnValueChange(func(key trackerAnnouncerKey, old, new g.Option[int]) {
		panicif.GreaterThan(new.Value, maxConcurrentAnnouncesPerTracker)
		me.updateTrackerAnnounceHead(key)
	})
}

func (me *regularTrackerAnnounceDispatcher) initTimer() {
	me.timer.Init(mytimer.Immediate(), me.timerFunc)
}

func (me *regularTrackerAnnounceDispatcher) initTimerNoop() {
	me.timer.Init(mytimer.Immediate(), func() mytimer.TimeValue {
		return mytimer.Never()
	})
}

// Updates the derived tracker announce head table.
func (me *regularTrackerAnnounceDispatcher) updateTrackerAnnounceHead(url trackerAnnouncerKey) {
	new := me.getTrackerNextAnnounce(url)
	if new.Ok {
		tr := g.OptionFromTuple(me.trackerAnnouncing.Get(url)).Value
		me.trackerAnnounceHead.CreateOrReplace(trackerAnnounceHeadRecord{
			trackerRequests:    tr,
			nextAnnounceRecord: new.Unwrap(),
		})
	} else {
		//fmt.Println("looking up", url, "got nothing")
		key := me.trackerAnnounceHead.MinRecord()
		key.url = url
		me.trackerAnnounceHead.Delete(key)
	}
	panicif.NotEq(me.trackerAnnounceHead.Len(), me.nextAnnounce.Len())
	panicif.GreaterThan(me.trackerAnnounceHead.Len(), len(me.trackerClients))
	me.updateTimer()
}

func nextAnnounceRecordFromParts(key torrentTrackerAnnouncerKey, input nextAnnounceInput) nextAnnounceRecord {
	return nextAnnounceRecord{
		torrentTrackerAnnouncerKey: key,
		nextAnnounceInput:          input,
	}
}

func nextAnnounceRecordFromPair(from indexed.Pair[torrentTrackerAnnouncerKey, nextAnnounceInput]) nextAnnounceRecord {
	return nextAnnounceRecordFromParts(from.Left, from.Right)
}

func announceIndexCompare(a, b nextAnnounceRecord) int {
	return cmp.Or(
		cmp.Compare(a.url, b.url),
		compareNextAnnounce(a.nextAnnounceInput, b.nextAnnounceInput),
		a.ShortInfohash.Compare(b.ShortInfohash),
	)
}

type infohashConcurrency struct {
	count int
}

func (me *regularTrackerAnnounceDispatcher) infohashBusy(ih shortInfohash) bool {
	return g.OptionFromTuple(me.infohashAnnouncing.Get(ih)).Value.count > 0
}

// Picks the best announce with a deadline for a given tracker.
func (me *regularTrackerAnnounceDispatcher) getTrackerNextAnnounce(key trackerAnnouncerKey) (ret g.Option[nextAnnounceRecord]) {
	panicif.NotEq(me.announceIndex.Len(), me.announceData.Len())
	gte := me.announceIndex.MinRecord()
	gte.url = key
	ret = me.announceIndex.GetGte(gte)
	if !ret.Ok {
		return
	}
	if ret.Value.active || ret.Value.url != key {
		ret.SetNone()
	}
	return
}

var nextAnnounceRecordCols = []any{
	"Tracker",
	"ShortInfohash",
	"active",
	"Overdue",
	"UntilWhen",
	"|ih|",
	"WantPeers",
	"NeedData",
	"Progress",
	"Webseeds",
	"Event",
	"status line",
}

func (me *regularTrackerAnnounceDispatcher) printNextAnnounceRecordTable(
	sw statusWriter,
	table indexed.Index[nextAnnounceRecord],
) {
	tab := sw.tab()
	tab.cols(nextAnnounceRecordCols...)
	tab.row()
	for r := range table.Iter {
		me.putNextAnnounceRecordCols(tab, r)
		tab.row()
	}
	tab.end()
}

func (me *regularTrackerAnnounceDispatcher) printNextAnnounceTable(
	sw statusWriter,
	table indexed.Index[trackerAnnounceHeadRecord],
) {
	tab := sw.tab()
	tab.cols("#tr")
	tab.cols(nextAnnounceRecordCols...)
	tab.row()
	for r := range table.Iter {
		tab.cols(r.trackerRequests)
		me.putNextAnnounceRecordCols(tab, r.nextAnnounceRecord)
		tab.row()
	}
	tab.end()
}

func (me *regularTrackerAnnounceDispatcher) putNextAnnounceRecordCols(
	tab *tableWriter,
	r nextAnnounceRecord,
) {
	t := me.torrentFromShortInfohash(r.ShortInfohash)
	progress := "dropped"
	if t != nil {
		if t.haveInfo() {
			progress = fmt.Sprintf("%d%%", int(100*t.progressUnitFloat()))
		} else {
			progress = "noinfo"
		}
	}
	tab.cols(
		r.url,
		r.ShortInfohash,
		r.active,
		r.overdue,
		time.Until(r.When),
		r.infohashBusy,
		r.torrent.Value.WantPeers,
		r.torrent.Value.NeedData,
		progress,
		r.torrent.Value.HasActiveWebseedRequests,
		r.AnnounceEvent,
		regularTrackerScraperStatusLine(*me.announceStates[r.torrentTrackerAnnouncerKey]),
	)
}

func (me *regularTrackerAnnounceDispatcher) writeStatus(w io.Writer) {
	sw := statusWriter{w: w}
	// TODO: Print active announces
	sw.f("timer next: %v\n", time.Until(me.timer.When().Time))
	sw.f("Next announces:\n")
	for sw := range indented(sw) {
		me.printNextAnnounceRecordTable(sw, me.announceIndex)
	}
	fmt.Fprintln(sw, "Next announces")
	for sw := range sw.indented() {
		me.printNextAnnounceTable(sw, me.nextAnnounce)
	}
}

func (me *regularTrackerAnnounceDispatcher) dumpOverdueIndex(now time.Time) {
	for r := range me.overdueIndex.Iter {
		key := r.torrentTrackerAnnouncerKey
		fmt.Println(key, r.overdue, r.When, now)
	}
}

// This moves values that have When that have passed, so we compete on other parts of the priority
// if there is more than one pending. This can be done with another index, and have values move back
// the other way to simplify things.
func (me *regularTrackerAnnounceDispatcher) updateOverdue() {
	now := time.Now()
	start := me.overdueIndex.MinRecord()
	start.When = now.Add(1)
	end := me.overdueIndex.MinRecord()
	end.overdue = false
	end.When = now.Add(1)

	// This stops recursive use while we pivot on a fixed now. We commit to the full update key
	// set now.
	var updateKeys []torrentTrackerAnnouncerKey
	for r := range indexed.IterRange(me.overdueIndex, start, end) {
		updateKeys = append(updateKeys, r.torrentTrackerAnnouncerKey)
	}
	for _, key := range updateKeys {
		// There's no guarantee we actually change anything, the overdue might remain the same due
		// to timing.
		panicif.False(me.announceData.Update(
			key,
			func(value nextAnnounceInput) nextAnnounceInput {
				// Let the insteadOf trigger update overdue for.
				return value
			},
		).Exists)
	}
}

func (me *regularTrackerAnnounceDispatcher) timerFunc() mytimer.TimeValue {
	me.torrentClient.lock()
	ret := me.step()
	me.torrentClient.unlock()
	return ret
}

// The progress method, called by the timer.
func (me *regularTrackerAnnounceDispatcher) step() mytimer.TimeValue {
	if len(me.pendingTorrentInputUpdates) != 0 {
		started := time.Now()
		inputs := len(me.pendingTorrentInputUpdates)
		for t := range me.pendingTorrentInputUpdates {
			me.updateTorrentInput(t)
			delete(me.pendingTorrentInputUpdates, t)
		}
		since := time.Since(started)
		if since >= 20*time.Millisecond && me.slow.Try() {
			me.logger.Warn("updating torrent inputs was slow", "took", since, "torrents", inputs)
		}
	}
	me.dispatchAnnounces()
	// We *are* the Sen... Timer.
	return me.nextTimerDelay()
}

func (me *regularTrackerAnnounceDispatcher) addKey(key torrentTrackerAnnouncerKey) bool {
	t := me.torrentFromShortInfohash(key.ShortInfohash)
	if t == nil {
		// Crude, but the torrent was already dropped. We probably called AddTrackers late. The
		// caller must not record the key in that case, or updateTorrentInput will panic on the
		// missing announceData entry.
		return false
	}
	g.MakeMapIfNil(&me.torrentForAnnounceRequests)
	// This can be duplicated when there's multiple trackers for a short infohash. That's fine.
	me.torrentForAnnounceRequests[key.ShortInfohash] = weak.Make(t)
	if !g.MapContains(me.announceStates, key) {
		g.MakeMapIfNil(&me.announceStates)
		g.MapMustAssignNew(me.announceStates, key, g.PtrTo(announceState{}))
	}
	// A tracker removed (ModifyTrackers) and added back before it was forgotten is in use again.
	g.MapMustGet(me.announceStates, key).trackerRemoved = false
	t.regularTrackerAnnounceState[key] = g.MapMustGet(me.announceStates, key)
	if me.announceData.ContainsKey(key) {
		me.resetAnnounceStateForReadd(key)
		res := me.announceData.Update(key, func(av nextAnnounceInput) nextAnnounceInput {
			av.torrent = me.makeTorrentInput(t)
			av.nextAnnounceStateInput = me.makeAnnounceStateInput(key)
			return av
		})
		panicif.False(res.Exists)
		me.updateTimer()
		return true
	}
	me.announceData.Create(key, nextAnnounceInput{
		torrent:                me.makeTorrentInput(t),
		nextAnnounceStateInput: me.makeAnnounceStateInput(key),
		infohashBusy:           me.infohashBusy(key.ShortInfohash),
	})
	me.updateTimer()
	return true
}

// Returns nil if the torrent was dropped.
func (me *regularTrackerAnnounceDispatcher) torrentFromShortInfohash(short shortInfohash) *Torrent {
	return me.torrentClient.torrentsByShortHash[short]
}

const maxConcurrentAnnouncesPerTracker = 2

// Returns true if an announce was dispatched and should be tried again.
func (me *regularTrackerAnnounceDispatcher) dispatchAnnounces() {
	// Should only need to do this once, and only here: By moving the overdue forward, we ignore
	// "When" for anything that's ready. We also don't block so time shouldn't advance meaningfully
	// while we perform dispatching.
	me.updateOverdue()
	for {
		next := me.getNextAnnounce()
		if !next.Ok {
			break
		}
		t := me.torrentFromShortInfohash(next.Value.ShortInfohash)
		// Check that torrent input synchronization is working. At this point, running in the
		// dispatcher role, everything should be synced. Other state in the announce data index is
		// now the original.
		{
			actual := next.Value.torrent
			expected := me.makeTorrentInput(t)
			if actual != expected {
				me.logger.Warn("announce dispatcher torrent input is not synced",
					"expected", fmt.Sprintf("%#v", expected),
					"actual", fmt.Sprintf("%#v", actual))
			}
		}
		if !next.Value.overdue {
			break
		}
		// Pretty sure active stuff shouldn't even be yielded here. Let's check the original
		// assertions for now.
		now := time.Now()
		if next.Value.active || next.Value.When.After(now) {
			me.dumpOverdueIndex(now)
			panic(fmt.Sprintf("bad next announce (now=%v): %#v", now, next.Value))
		}
		me.startAnnounce(next.Value.torrentTrackerAnnouncerKey)
	}
}

func (me *regularTrackerAnnounceDispatcher) startAnnounce(key torrentTrackerAnnouncerKey) {
	next, ok := me.announceData.Get(key)
	panicif.False(ok)
	panicif.NotEq(
		me.announceData.Update(key, func(r nextAnnounceInput) nextAnnounceInput {
			panicif.True(r.active)
			r.active = true
			return r
		}),
		indexed.UpdateResult{
			Exists:  true,
			Changed: true,
		},
	)
	me.alterInfohashConcurrency(key.ShortInfohash, func(existing int) int {
		return existing + 1
	})
	me.trackerAnnouncing.UpdateOrCreate(key.url, func(i int) int {
		return i + 1
	})
	// Everything the announce needs from the torrent is gathered here, while the dispatcher holds
	// the Client lock anyway, so the attempter can go straight to the network.
	res := announceResult{
		key:    key,
		logger: me.logger.With("short infohash", key.ShortInfohash, "url", key.url),
		t:      me.getTorrentForAnnounceRequest(key.ShortInfohash),
		tc:     me.trackerClients[key.url].client,
	}
	if res.t != nil {
		// A logger that includes the nice torrent group so we know what the announce is for.
		res.logger = res.logger.With(res.t.slogGroup())
		res.req = res.t.announceRequest(next.AnnounceEvent, key.ShortInfohash)
	}
	go me.singleAnnounceAttempter(res)
}

func (me *regularTrackerAnnounceDispatcher) alterInfohashConcurrency(ih shortInfohash, update func(existing int) int) {
	me.infohashAnnouncing.Alter(
		ih,
		func(ic infohashConcurrency, b bool) (infohashConcurrency, bool) {
			ic.count = update(ic.count)
			panicif.LessThan(ic.count, 0)
			return ic, ic.count > 0
		})
}

func (me *regularTrackerAnnounceDispatcher) finishedAnnounce(key torrentTrackerAnnouncerKey) {
	me.alterInfohashConcurrency(key.ShortInfohash, func(existing int) int { return existing - 1 })
	me.announceData.Update(key, func(r nextAnnounceInput) nextAnnounceInput {
		panicif.False(r.active)
		r.active = false
		// Should this be from the updateTorrentInput method?
		r.torrent = me.makeTorrentInput(me.torrentFromShortInfohash(key.ShortInfohash))
		return r
	})
	me.trackerAnnouncing.Update(key.url, func(i int) int {
		return i - 1
	})
	me.updateTimer()
}

// Forgets everything held for a key that has nothing left to announce. A zero When sorts as
// overdue forever, so a lingering record would head the queue and stop the timer for every other
// key.
func (me *regularTrackerAnnounceDispatcher) forgetKey(key torrentTrackerAnnouncerKey) {
	me.announceData.Delete(key)
	delete(me.announceStates, key)
	for k := range me.announceStates {
		if k.ShortInfohash == key.ShortInfohash {
			return
		}
	}
	if me.torrentFromShortInfohash(key.ShortInfohash) == nil {
		delete(me.torrentForAnnounceRequests, key.ShortInfohash)
	}
}

func (me *regularTrackerAnnounceDispatcher) syncAnnounceState(key torrentTrackerAnnouncerKey) {
	input := me.makeAnnounceStateInput(key)

	if input.When.IsZero() {
		me.forgetKey(key)
		return
	}

	me.announceData.UpdateOrCreate(key, func(old nextAnnounceInput) nextAnnounceInput {
		old.nextAnnounceStateInput = input
		return old
	})
}

func (me *regularTrackerAnnounceDispatcher) updateTorrentInput(t *Torrent) {
	input := me.makeTorrentInput(t)
	for key := range t.regularTrackerAnnounceState {
		panicif.Zero(key.url)
		panicif.Zero(key.ShortInfohash)
		if cur := me.torrentFromShortInfohash(key.ShortInfohash); cur != nil && cur != t {
			// t was dropped and re-added as another Torrent, which owns the key's input now.
			continue
		}
		if !me.announceData.ContainsKey(key) {
			// t was dropped and the key was removed as dormant (nothing left to announce).
			continue
		}
		// Avoid clobbering derived and unrelated values (overdue and active).
		res := me.announceData.Update(
			key,
			func(av nextAnnounceInput) nextAnnounceInput {
				av.torrent = input
				// Because completion event
				av.nextAnnounceStateInput = me.makeAnnounceStateInput(key)
				return av
			},
		)
		panicif.False(res.Exists)
		if cur, _ := me.announceData.Get(key); cur.When.IsZero() && !cur.active {
			me.forgetKey(key)
		}
	}
}

func (me *regularTrackerAnnounceDispatcher) nextTimerDelay() mytimer.TimeValue {
	if len(me.pendingTorrentInputUpdates) != 0 {
		return mytimer.Immediate()
	}
	next := me.getNextAnnounce()
	return mytimer.FromTime(next.Value.When)
}

func (me *regularTrackerAnnounceDispatcher) updateTimer() {
	me.timer.Update(me.nextTimerDelay())
}

// Announces without the Client lock and hands the outcome back to be applied with it.
func (me *regularTrackerAnnounceDispatcher) singleAnnounceAttempter(res announceResult) {
	if res.t != nil {
		me.singleAnnounce(&res)
	}
	me.queueResult(res)
}

// Actually do an announce. We know *Torrent is accessible.
func (me *regularTrackerAnnounceDispatcher) singleAnnounce(res *announceResult) {
	ctx, cancel := context.WithTimeout(context.TODO(), tracker.DefaultTrackerAnnounceTimeout)
	defer cancel()
	res.logger.Debug("announcing", "req", res.req)
	res.resp, res.err = res.tc.Announce(ctx, res.req, me.getAnnounceOpts())
	res.completed = time.Now()
	level := slog.LevelDebug
	if res.err != nil {
		level = analog.SlogErrorLevel(res.err).UnwrapOr(level)
	}
	// numPeers is (.resp.Peers | length) with jq...
	res.logger.Log(context.Background(), level, "announced", "resp", res.resp, "err", res.err)
}

// Queues a finished announce. Taking the Client lock once per announce has every announce of a
// burst (all trackers of a newly added torrent, say) queue up for it in front of the peer
// connections, so whoever finds no one applying results takes the lock and applies all of them,
// including those that arrive meanwhile.
func (me *regularTrackerAnnounceDispatcher) queueResult(res announceResult) {
	me.resultsMu.Lock()
	me.results = append(me.results, res)
	if me.resultsDraining {
		me.resultsMu.Unlock()
		return
	}
	me.resultsDraining = true
	me.resultsMu.Unlock()

	me.torrentClient.lock()
	defer me.torrentClient.unlock()
	for {
		me.resultsMu.Lock()
		batch := me.results
		me.results = nil
		if len(batch) == 0 {
			me.resultsDraining = false
			me.resultsMu.Unlock()
			return
		}
		me.resultsMu.Unlock()
		for _, r := range batch {
			me.applyResult(r)
		}
	}
}

func (me *regularTrackerAnnounceDispatcher) applyResult(res announceResult) {
	defer me.finishedAnnounce(res.key)
	if res.t == nil {
		res.logger.Debug("skipping announce for GCed torrent")
		me.updateAnnounceState(res.key, func(state *announceState) {
			state.Err = errors.New("announce skipped: Torrent GCed")
			state.lastAttemptCompleted = time.Now()
			state.reannounce = false
		})
		me.updateTimer()
		return
	}
	me.updateAnnounceState(res.key, func(state *announceState) {
		state.Err = res.err
		state.lastAttemptCompleted = res.completed
		state.reannounce = false
		if res.err != nil {
			state.consecutiveFailures++
		} else {
			state.consecutiveFailures = 0
			state.lastOk = lastAnnounceOk{
				AnnouncedEvent: res.req.Event,
				// The tracker controls this. Don't let it make us reannounce in a tight loop.
				Interval:  max(time.Duration(res.resp.Interval)*time.Second, minAnnounceInterval),
				NumPeers:  len(res.resp.Peers),
				Completed: res.completed,
			}
			if res.req.Event == tracker.Completed {
				state.sentCompleted = true
			}
		}
	})
	res.t.addPeers(peerInfos(nil).AppendFromTracker(res.resp.Peers))
}

// Updates the announce state, shared by regularTrackerAnnounceDispatcher and Torrent, but it lives in Torrent
// for now.
func (me *regularTrackerAnnounceDispatcher) updateAnnounceState(
	key torrentTrackerAnnouncerKey,
	update func(state *announceState),
) {
	// It should always be inserted before an update could occur. It should only be removed by the
	// dispatcher. So it should never be nil here.
	as := me.announceStates[key]
	update(as)
	me.syncAnnounceState(key)
}

func (me *regularTrackerAnnounceDispatcher) resetAnnounceStateForReadd(key torrentTrackerAnnouncerKey) {
	me.updateAnnounceState(key, func(state *announceState) {
		state.lastOk = lastAnnounceOk{}
		state.Err = nil
		state.lastAttemptCompleted = time.Time{}
		state.sentCompleted = false
		state.reannounce = false
	})
}

func (me *regularTrackerAnnounceDispatcher) getAnnounceOpts() trHttp.AnnounceOpt {
	cfg := me.torrentClient.config
	return trHttp.AnnounceOpt{
		UserAgent: cfg.HTTPUserAgent,
		// TODO: Bring this back.
		//HostHeader:          me.urlHost,
		ClientIp4:           cfg.PublicIp4,
		ClientIp6:           cfg.PublicIp6,
		HttpRequestDirector: cfg.HttpRequestDirector,
	}
}

// Picks the most eligible announce then filters it if it's not allowed.
func (me *regularTrackerAnnounceDispatcher) getNextAnnounce() (_ g.Option[nextAnnounceRecord]) {
	// Next announce sorts first on tracker requests, so we can't starve ourselves here I think.
	v, ok := me.nextAnnounce.GetFirst()
	ok = ok && !v.active && v.trackerRequests < maxConcurrentAnnouncesPerTracker
	return g.OptionFromTuple(v.nextAnnounceRecord, ok)
}

func (me *regularTrackerAnnounceDispatcher) makeAnnounceStateInput(key torrentTrackerAnnouncerKey) nextAnnounceStateInput {
	panicif.Zero(me.torrentClient)
	state := me.announceStates[key]
	event, when := me.nextAnnounceEvent(key)
	return nextAnnounceStateInput{
		AnnounceEvent:      event,
		When:               when,
		LastAnnounceFailed: state.Err != nil,
	}
}

func (me *regularTrackerAnnounceDispatcher) makeTorrentInput(t *Torrent) (_ g.Option[nextAnnounceTorrentInput]) {
	// No torrent means the client has lost interest and the dispatcher just does followup actions.
	// If we drop a torrent, we still end up here but with a torrent that should result in None, so
	// check for that.
	if t == nil || t.isDropped() {
		return
	}
	return g.Some(nextAnnounceTorrentInput{
		NeedData:                 t.needData(),
		WantPeers:                t.wantPeers(),
		HasActiveWebseedRequests: t.hasActiveWebseedRequests(),
	})
}

// Make zero/default unhandled AnnounceEvent sort last.
var eventOrdering = map[tracker.AnnounceEvent]int{
	tracker.Started: -4, // Get peers ASAP
	tracker.Stopped: -3, // Stop unwanted peers ASAP
	// Maybe prevent seeders from connecting to us. We want to send this before Stopped, but also we
	// don't want people connecting to us if we are stopped and can only get out a single message.
	// Really we should send this before Stopped...
	tracker.Completed: -2,
	tracker.None:      -1, // Regular maintenance
}

func overdueIndexCompare(a, b nextAnnounceRecord) (ret int) {
	ret = compareOverdue(a.nextAnnounceInput, b.nextAnnounceInput)
	if ret != 0 {
		return
	}
	return a.torrentTrackerAnnouncerKey.Compare(b.torrentTrackerAnnouncerKey)
}

func compareOverdue(a, b nextAnnounceInput) int {
	return cmp.Or(
		-extracmp.CompareBool(a.overdue, b.overdue),
		a.When.Compare(b.When),
	)
}

func compareNextAnnounce(ar, br nextAnnounceInput) (ret int) {
	// What about pushing back based on last announce failure? Some infohashes aren't liked by
	// trackers.

	ret = cmp.Or(
		extracmp.CompareBool(ar.active, br.active),
		-extracmp.CompareBool(ar.overdue, br.overdue),
	)
	if ret != 0 {
		return
	}
	panicif.NotEq(ar.overdue, br.overdue)
	overdue := ar.overdue
	whenCmp := ar.When.Compare(br.When)
	if !overdue {
		ret = whenCmp
		if ret != 0 {
			return
		}
	}
	return cmp.Or(
		extracmp.CompareBool(ar.infohashBusy, br.infohashBusy),
		-extracmp.CompareBool(ar.torrent.Ok, br.torrent.Ok),
		-extracmp.CompareBool(ar.torrent.Value.WantPeers, br.torrent.Value.WantPeers),
		-extracmp.CompareBool(ar.torrent.Value.NeedData, br.torrent.Value.NeedData),
		extracmp.CompareBool(ar.torrent.Value.HasActiveWebseedRequests, br.torrent.Value.HasActiveWebseedRequests),
		cmp.Compare(eventOrdering[ar.AnnounceEvent], eventOrdering[br.AnnounceEvent]),
		// Sort on when again, to order amongst announces with the same priorities. Not sure if we
		// want this. Might be masking or fixing a bug in overdue handling.
		whenCmp,
	)
}

type nextAnnounceRecord struct {
	torrentTrackerAnnouncerKey
	nextAnnounceInput
}

type nextAnnounceInput struct {
	torrent g.Option[nextAnnounceTorrentInput]
	nextAnnounceStateInput
	// Another announce for the infohash is running.
	infohashBusy bool
	overdue      bool
	active       bool
}

type nextAnnounceStateInput struct {
	AnnounceEvent      tracker.AnnounceEvent
	When               time.Time
	LastAnnounceFailed bool
}

type nextAnnounceTorrentInput struct {
	NeedData                 bool
	WantPeers                bool
	HasActiveWebseedRequests bool
}

// when.IsZero if there's nothing to do and the data can be forgotten.
func (me *regularTrackerAnnounceDispatcher) nextAnnounceEvent(key torrentTrackerAnnouncerKey) (event tracker.AnnounceEvent, when time.Time) {
	state := g.MapMustGet(me.announceStates, key)
	lastOk := state.lastOk
	t := me.torrentFromShortInfohash(key.ShortInfohash)
	if state.trackerRemoved {
		// The torrent no longer uses this tracker (Torrent.ModifyTrackers): leave it as if the
		// torrent had been dropped.
		t = nil
	}
	if t == nil {
		// Our lastOk attempt was an error.
		if state.Err != nil {
			return
		}
		// We've never announced
		if lastOk.Completed.IsZero() {
			return
		}
		// We already left
		if lastOk.AnnouncedEvent == tracker.Stopped {
			return
		}
		return tracker.Stopped, time.Now()
	}
	// Extend `when` if there was an error on the lastOk attempt. Not required for Stopped because
	// that gives up on error anyway.
	defer func() {
		if state.Err == nil || when.IsZero() {
			return
		}
		minWhen := state.lastAttemptCompleted.Add(
			me.torrentClient.config.failedAnnounceInterval(state.consecutiveFailures))
		if when.Before(minWhen) {
			when = minWhen
		}
	}()
	if !state.sentCompleted && t.sawInitiallyIncompleteData && t.haveAllPieces() {
		return tracker.Completed, time.Now()
	}
	if lastOk.Completed.IsZero() || lastOk.AnnouncedEvent == tracker.Stopped {
		// Returning now should be fine as sorting should occur on "overdue" derived value.
		return tracker.Started, time.Now()
	}
	if state.reannounce {
		// Torrent.Reannounce asked for an announce now, whatever the interval.
		return tracker.None, time.Now()
	}
	// TODO: Shorten and modify intervals here. Check for completion/stopped etc.
	return tracker.None, lastOk.Completed.Add(lastOk.Interval)
}

// The shortest reannounce interval we accept from a tracker.
const minAnnounceInterval = time.Minute

type lastAnnounceOk struct {
	AnnouncedEvent tracker.AnnounceEvent
	Interval       time.Duration
	Completed      time.Time
	NumPeers       int
}

type announceState struct {
	// An announce is wanted now, whatever the interval (Torrent.Reannounce). Cleared when one is
	// attempted.
	reannounce           bool
	lastOk               lastAnnounceOk
	Err                  error
	lastAttemptCompleted time.Time
	// Announces that failed in a row, for the retry interval. Reset by the next one that works.
	consecutiveFailures int
	// Has ever sent completed event. Should only be sent once.
	sentCompleted bool
	// The torrent no longer uses this tracker (Torrent.ModifyTrackers): it's sent Stopped if it was
	// announced to, then forgotten. Cleared if the tracker is added back.
	trackerRemoved bool
}

func (cl *Client) startTrackerAnnouncer(u *url.URL, urlStr trackerAnnouncerKey) error {
	return cl.regularTrackerAnnounceDispatcher.initTrackerClient(u, urlStr, cl.config, cl.slogger)
}

func (me *regularTrackerAnnounceDispatcher) initTrackerClient(
	u *url.URL,
	urlStr trackerAnnouncerKey,
	config *ClientConfig,
	logger *slog.Logger,
) error {
	panicif.NotEq(u.String(), string(urlStr))
	if g.MapContains(me.trackerClients, urlStr) {
		return nil
	}
	// Need deep copy
	if u.User != nil {
		return errors.New("tracker urls with user info are not supported")
	}
	// Parts of the old Announce code, here for reference, to help with mapping configuration to the
	// new global client tracker implementation.
	/*
		res, err := tracker.Announce{
			Context:             ctx,
			HttpProxy:           me.t.cl.config.HTTPProxy,
			HttpRequestDirector: me.t.cl.config.HttpRequestDirector,
			DialContext:         me.t.cl.config.TrackerDialContext,
			ListenPacket:        me.t.cl.config.TrackerListenPacket,
			UserAgent:           me.t.cl.config.HTTPUserAgent,
			TrackerUrl:          me.trackerUrl(ip),
			Request:             req,
			HostHeader:          me.u.Host,
			ServerName:          me.u.Hostname(),
			UdpNetwork:          me.u.Scheme,
			ClientIp4:           krpc.NodeAddr{IP: me.t.cl.config.PublicIp4},
			ClientIp6:           krpc.NodeAddr{IP: me.t.cl.config.PublicIp6},
			Logger:              me.t.logger,
		}.Do()

		cl, err := NewClient(me.TrackerUrl, NewClientOpts{
			Http: trHttp.NewClientOpts{
				Proxy:       me.HttpProxy,
				DialContext: me.DialContext,
				ServerName:  me.ServerName,
			},
			UdpNetwork:   me.UdpNetwork,
			Logger:       me.Logger.WithContextValue(fmt.Sprintf("tracker client for %q", me.TrackerUrl)),
			ListenPacket: me.ListenPacket,
		})
		if err != nil {
			return
		}
		defer cl.Close()
		if me.Context == nil {
			// This is just to maintain the old behaviour that should be a timeout of 15s. Users can
			// override it by providing their own Context. See comments elsewhere about longer timeouts
			// acting as rate limiting overloaded trackers.
			ctx, cancel := context.WithTimeout(context.Background(), DefaultTrackerAnnounceTimeout)
			defer cancel()
			me.Context = ctx
		}
		return cl.Announce(me.Context, me.Request, trHttp.AnnounceOpt{
			UserAgent:           me.UserAgent,
			HostHeader:          me.HostHeader,
			ClientIp4:           me.ClientIp4.IP,
			ClientIp6:           me.ClientIp6.IP,
			HttpRequestDirector: me.HttpRequestDirector,
		})
	*/
	var udpSocket *udp.Socket
	switch u.Scheme {
	case "udp", "udp4", "udp6":
		udpSocket = me.udpSocket(u.Scheme, config, logger)
	}
	tc, err := tracker.NewClient(string(urlStr), tracker.NewClientOpts{
		Http: trHttp.NewClientOpts{
			Proxy:              config.HTTPProxy,
			DialContext:        config.TrackerDialContext,
			ServerName:         u.Hostname(),
			InsecureSkipVerify: config.TrackerInsecureSkipVerify,
		},
		UdpNetwork:   u.Scheme,
		Slogger:      logger.With("trackerUrl", string(urlStr)),
		ListenPacket: config.TrackerListenPacket,
		UdpSocket:    udpSocket,
	})
	if err != nil {
		return err
	}
	//ta := &regularTrackerAnnounceDispatcher{
	//	trackerClient: tc,
	//	torrentClient: cl,
	//	urlStr:        urlStr,
	//	urlHost:       u.Host,
	//	logger:        cl.slogger.With("tracker", u.String()),
	//}
	value := trackerClientsValue{
		client: tc,
	}

	g.MakeMapIfNil(&me.trackerClients)
	// TODO: Put the urlHost from here.
	g.MapMustAssignNew(me.trackerClients, urlStr, &value)
	return nil
}

// Closes the tracker clients. Announces still in flight fail.
func (me *regularTrackerAnnounceDispatcher) close() (errs []error) {
	for _, v := range me.trackerClients {
		if err := v.client.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return
}

// Returns nil if the Torrent has been GCd. Use this lazily as a way to stop caring about announcing
// something, if we don't get to sending Completed or error in time.
func (me *regularTrackerAnnounceDispatcher) getTorrentForAnnounceRequest(ih shortInfohash) *Torrent {
	return g.MapMustGet(me.torrentForAnnounceRequests, ih).Value()
}

func (me *regularTrackerAnnounceDispatcher) pendTorrentInputUpdate(t *Torrent) {
	t.cl.assertExclusive()
	// With trackers disabled there is nothing to announce, and the dispatcher timer can never
	// run again, so a pending update would retain the torrent indefinitely.
	if t.cl.config.DisableTrackers {
		return
	}
	if g.MapContains(me.pendingTorrentInputUpdates, t) {
		return
	}
	me.pendingTorrentInputUpdates[t] = struct{}{}
	// The timer may be waiting for a regular announce far in the future. Bring it forward so the
	// update, such as a dropped torrent's Stopped announce, isn't held back until then.
	me.updateTimer()
}
