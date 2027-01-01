package torrent

import (
	"fmt"
	"log/slog"
	"sync/atomic"

	"github.com/anacrolix/torrent/webseed"
)

// A wrapper around webseed.Request with extra state for WebSeed.
type webseedRequest struct {
	// Fingers out.
	request webseed.Request
	logger  *slog.Logger
	// First assigned in the range.
	begin RequestIndex
	// The next to be read.
	next RequestIndex
	// One greater than the end of the range. With the runs scheduler, the end of the run's
	// territory, which peers pull back and the run pushes out again. See request-runs.go.
	end       RequestIndex
	cancelled atomic.Bool

	// The rest is for the runs scheduler.

	ws *WebSeed
	// One greater than the last chunk of the response.
	httpEnd RequestIndex
	rate    runRate
	// The territory has been given up, and the request is finishing.
	released bool
	// Started for a piece a reader wants, so the reader is expected to want what follows.
	forReader bool
	// Not reading the response, waiting for a reader to want more of it.
	parked bool
	wake   chan struct{}
	// Nothing has been read since the run was parked. The server might have given up on it.
	resumed bool
}

func (me *webseedRequest) Close() {
	me.request.Close()
}

// Record that it was exceptionally cancelled. Require that Torrent be passed so we can ensure
// announce dispatcher is updated.
func (me *webseedRequest) Cancel(cause string, t *Torrent) bool {
	me.request.Cancel(stringError(cause))
	if !me.cancelled.Swap(true) {
		if webseed.PrintDebug {
			me.logger.Debug("webseed request cancelled", "cause", cause)
		}
		t.deferUpdateRegularTrackerAnnouncing()
		return true
	}
	return false
}

func (me *webseedRequest) String() string {
	s := fmt.Sprintf("%v of [%v-%v)", me.next, me.begin, me.end)
	if me.cancelled.Load() {
		s += " (cancelled)"
	}
	return s
}
