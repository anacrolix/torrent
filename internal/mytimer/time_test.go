package mytimer

import (
	"testing"
	"time"

	"github.com/go-quicktest/qt"
)

func TestNowAfterZero(t *testing.T) {
	qt.Check(t, qt.IsTrue(time.Now().After(time.Time{})))
}

// An Update that comes when the callback has already decided on the next delay isn't lost.
func TestUpdateWhileCallbackRuns(t *testing.T) {
	var timer Timer
	calls := make(chan struct{})
	timer.Init(Immediate(), func() TimeValue {
		calls <- struct{}{}
		calls <- struct{}{}
		return Never()
	})
	<-calls
	timer.Update(FromTime(time.Now().Add(time.Hour)))
	timer.Update(Immediate())
	<-calls
	select {
	case <-calls:
		<-calls
	case <-time.After(10 * time.Second):
		t.Fatal("the update was lost")
	}
	// Nothing more to do.
	select {
	case <-calls:
		t.Fatal("called again")
	case <-time.After(50 * time.Millisecond):
	}
}
