//go:build !nowebtorrent

package torrent

import (
	"testing"

	qt "github.com/go-quicktest/qt"
)

type closerFunc func() error

func (f closerFunc) Close() error {
	return f()
}

// A WebRTC data channel for a torrent the Client doesn't have is closed without any Client lock
// held. Closing it tears down the PeerConnection, which waits on the remote end, so a websocket
// tracker could otherwise freeze the whole Client (ANT-2026-P5HCO5A7).
func TestWebRtcConnForUnloadedTorrentClosedUnlocked(t *testing.T) {
	cl, err := NewClient(TestingConfig(t))
	qt.Assert(t, qt.IsNil(err))
	defer cl.Close()
	closed := false
	lockHeld := false
	dc := closerFunc(func() error {
		closed = true
		lockHeld = !cl._mu.internal.TryLock()
		if !lockHeld {
			cl._mu.internal.Unlock()
		}
		return nil
	})
	_, ok := cl.webRtcConnTorrent(dc, [20]byte{1})
	qt.Check(t, qt.IsFalse(ok))
	qt.Check(t, qt.IsTrue(closed))
	qt.Check(t, qt.IsFalse(lockHeld), qt.Commentf("Client lock held while closing the data channel"))
}

func TestWebRtcConnForLoadedTorrentNotClosed(t *testing.T) {
	cl, err := NewClient(TestingConfig(t))
	qt.Assert(t, qt.IsNil(err))
	defer cl.Close()
	ih := [20]byte{2}
	tor, _ := cl.AddTorrentInfoHash(ih)
	closed := false
	got, ok := cl.webRtcConnTorrent(closerFunc(func() error {
		closed = true
		return nil
	}), ih)
	qt.Check(t, qt.IsTrue(ok))
	qt.Check(t, qt.Equals(got, tor))
	qt.Check(t, qt.IsFalse(closed))
}
