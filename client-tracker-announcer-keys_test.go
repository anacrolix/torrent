package torrent

import (
	"bytes"
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/anacrolix/torrent/tracker"
)

// Each table's marshalled key must order exactly as its compare function does.
func TestAnnounceKeyEncodingsMatchCompares(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	base := time.Now()
	genTime := func() time.Time {
		switch r.Intn(6) {
		case 0:
			return time.Time{}
		case 1:
			return time.Unix(-5, int64(r.Intn(3)))
		default:
			return base.Add(time.Duration(r.Intn(5)-2) * time.Duration([]int64{1, 1e9, 3600e9}[r.Intn(3)]))
		}
	}
	gen := func() (ret trackerAnnounceHeadRecord) {
		ret.trackerRequests = r.Intn(3) - 1
		ret.ShortInfohash[r.Intn(20)] = byte(r.Intn(3))
		ret.url = trackerAnnouncerKey(fmt.Sprintf("http://tracker%d.example%s", r.Intn(12), []string{"", "/", "/announce", ":80/a"}[r.Intn(4)]))
		ret.torrent.Ok = r.Intn(4) != 0
		if ret.torrent.Ok {
			ret.torrent.Value.NeedData = r.Intn(2) == 0
			ret.torrent.Value.WantPeers = r.Intn(2) == 0
			ret.torrent.Value.HasActiveWebseedRequests = r.Intn(2) == 0
		}
		ret.AnnounceEvent = tracker.AnnounceEvent(r.Intn(5))
		ret.When = genTime()
		ret.infohashBusy = r.Intn(2) == 0
		ret.overdue = r.Intn(2) == 0
		ret.active = r.Intn(3) == 0
		return
	}
	sign := func(i int) int {
		if i < 0 {
			return -1
		}
		if i > 0 {
			return 1
		}
		return 0
	}
	check := func(name string, a, b trackerAnnounceHeadRecord, want int, ka, kb []byte) {
		if got := bytes.Compare(ka, kb); sign(want) != got {
			t.Fatalf("%s: compare says %v, keys say %v\n%+v\n%+v\n%x\n%x", name, want, got, a, b, ka, kb)
		}
	}
	for range 300000 {
		a, b := gen(), gen()
		if r.Intn(3) == 0 {
			// Mostly-equal records exercise the later fields.
			c := a
			c.When = b.When
			if r.Intn(2) == 0 {
				c.ShortInfohash = b.ShortInfohash
			}
			if r.Intn(2) == 0 {
				c.url = b.url
			}
			if r.Intn(2) == 0 {
				c.AnnounceEvent = b.AnnounceEvent
			}
			b = c
		}
		check("announceData", a, b,
			a.torrentTrackerAnnouncerKey.Compare(b.torrentTrackerAnnouncerKey),
			appendTorrentTrackerAnnouncerKey(nil, a.torrentTrackerAnnouncerKey),
			appendTorrentTrackerAnnouncerKey(nil, b.torrentTrackerAnnouncerKey))
		check("announceIndex", a, b,
			announceIndexCompare(a.nextAnnounceRecord, b.nextAnnounceRecord),
			appendAnnounceIndexKey(nil, a.nextAnnounceRecord),
			appendAnnounceIndexKey(nil, b.nextAnnounceRecord))
		check("overdueIndex", a, b,
			overdueIndexCompare(a.nextAnnounceRecord, b.nextAnnounceRecord),
			appendOverdueIndexKey(nil, a.nextAnnounceRecord),
			appendOverdueIndexKey(nil, b.nextAnnounceRecord))
		check("nextAnnounce", a, b,
			compareTrackerAnnounceHead(a, b),
			appendTrackerAnnounceHeadKey(nil, a),
			appendTrackerAnnounceHeadKey(nil, b))
	}
}
