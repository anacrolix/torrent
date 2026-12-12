package torrent

import (
	"cmp"
	"encoding/binary"
	"time"

	"github.com/anacrolix/torrent/tracker"
)

// Order-preserving marshalling of the tracker announce tables' sort keys. Each append function
// writes the fields its table's compare function looks at, in the order it compares them, so that
// the bytes sort as the records do: big-endian integers with the sign bit flipped, a byte per
// bool, and a zero byte ending a URL that isn't the last field (URLs here come from
// url.URL.String, which has no zero bytes).

func appendBool(b []byte, v bool) []byte {
	if v {
		return append(b, 1)
	}
	return append(b, 0)
}

// Twelve bytes: seconds then nanoseconds, so that the zero time and times before 1970 sort
// correctly.
func appendTime(b []byte, t time.Time) []byte {
	b = binary.BigEndian.AppendUint64(b, uint64(t.Unix())^(1<<63))
	return binary.BigEndian.AppendUint32(b, uint32(t.Nanosecond()))
}

// eventOrdering, shifted to be unsigned.
func eventOrderByte(e tracker.AnnounceEvent) byte {
	switch e {
	case tracker.Started:
		return 0
	case tracker.Stopped:
		return 1
	case tracker.Completed:
		return 2
	case tracker.None:
		return 3
	default:
		return 4
	}
}

// See compareNextAnnounce.
func appendNextAnnounceInput(b []byte, in *nextAnnounceInput) []byte {
	b = appendBool(b, in.active)
	b = appendBool(b, !in.overdue)
	if in.overdue {
		// When doesn't count here for overdue announces.
		b = append(b, make([]byte, 12)...)
	} else {
		b = appendTime(b, in.When)
	}
	b = appendBool(b, in.infohashBusy)
	b = appendBool(b, !in.torrent.Ok)
	b = appendBool(b, !in.torrent.Value.WantPeers)
	b = appendBool(b, !in.torrent.Value.NeedData)
	b = appendBool(b, in.torrent.Value.HasActiveWebseedRequests)
	b = append(b, eventOrderByte(in.AnnounceEvent))
	return appendTime(b, in.When)
}

// See torrentTrackerAnnouncerKey.Compare. The URL is last, so it needs no terminator.
func appendTorrentTrackerAnnouncerKey(b []byte, k torrentTrackerAnnouncerKey) []byte {
	b = append(b, k.ShortInfohash[:]...)
	return append(b, k.url...)
}

// See announceIndexCompare.
func appendAnnounceIndexKey(b []byte, r nextAnnounceRecord) []byte {
	b = append(b, r.url...)
	b = append(b, 0)
	b = appendNextAnnounceInput(b, &r.nextAnnounceInput)
	return append(b, r.ShortInfohash[:]...)
}

// See overdueIndexCompare.
func appendOverdueIndexKey(b []byte, r nextAnnounceRecord) []byte {
	b = appendBool(b, !r.overdue)
	b = appendTime(b, r.When)
	return appendTorrentTrackerAnnouncerKey(b, r.torrentTrackerAnnouncerKey)
}

func compareTrackerAnnounceHead(a, b trackerAnnounceHeadRecord) int {
	return cmp.Or(
		cmp.Compare(a.trackerRequests, b.trackerRequests),
		compareNextAnnounce(a.nextAnnounceInput, b.nextAnnounceInput),
		a.torrentTrackerAnnouncerKey.Compare(b.torrentTrackerAnnouncerKey),
	)
}

// See compareTrackerAnnounceHead.
func appendTrackerAnnounceHeadKey(b []byte, r trackerAnnounceHeadRecord) []byte {
	b = binary.BigEndian.AppendUint64(b, uint64(r.trackerRequests)^(1<<63))
	b = appendNextAnnounceInput(b, &r.nextAnnounceInput)
	return appendTorrentTrackerAnnouncerKey(b, r.torrentTrackerAnnouncerKey)
}
