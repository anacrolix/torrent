package mytimer

import (
	"math"
	"time"

	"github.com/anacrolix/missinggo/v2/panicif"
	"github.com/anacrolix/sync"
)

// Very common pattern I have in my code, a timer that coordinates resets from the callback
// function, externally, and tracks when it's due. Only one instance of the timer callback can be
// running at a time, and that callback is responsible for also returning the next delay.
type Timer struct {
	mu     sync.RWMutex
	when   TimeValue
	f      Func
	t      *time.Timer
	inited bool
	// The callback is running.
	running bool
	// The earliest Update since the callback started. The callback may not have seen what it was for.
	missed TimeValue
}

func (me *Timer) Init(first TimeValue, f Func) {
	panicif.True(me.inited)
	me.inited = true
	me.f = f
	me.when = first
	d := time.Until(first.Time)
	if first.IsZero() {
		d = math.MaxInt64
	}
	// Should we Stop the timer if there's no initial delay set? We can't update the timer
	// externally unless we know if the timer is scheduled.
	me.t = time.AfterFunc(d, me.innerCallback)
}

func (me *Timer) update(when TimeValue) {
	me.mu.Lock()
	defer me.mu.Unlock()
	if me.running {
		if !when.IsZero() && (me.missed.IsZero() || when.Before(me.missed.Time)) {
			me.missed = when
		}
		return
	}
	// Avoid hammering the scheduler with changes. I think it's cheaper to hit the Timer mutex than
	// it is to reset the timer unnecessarily.
	if effectivelyEq(when, me.when) {
		return
	}
	if !me.t.Stop() {
		// Timer callback might be active.
		if !me.when.IsZero() {
			// Timer callback is about to run, and will see what the update is for.
			return
		}
	}
	me.reset(when)
}

func (me *Timer) reset(when TimeValue) {
	me.when = when
	if !me.when.IsZero() {
		panicif.True(me.t.Reset(time.Until(me.when.Time)))
	}
}
func (me *Timer) When() TimeValue {
	return me.when
}

func (me *Timer) innerCallback() {
	panicif.True(me.when.IsZero())
	panicif.True(me.when.After(time.Now()))
	// Nobody else can set it while we're running (when is non-zero and the timer has fired
	// already).
	me.mu.Lock()
	me.running = true
	me.mu.Unlock()
	when := me.f()
	me.mu.Lock()
	me.running = false
	// The callback decided on when before now, so an Update may have come after that.
	if !me.missed.IsZero() && (when.IsZero() || me.missed.Before(when.Time)) {
		when = me.missed
	}
	me.missed = Never()
	me.reset(when)
	me.mu.Unlock()
}

// Resets if the timer func hasn't fired.
func (me *Timer) Update(when TimeValue) {
	me.update(when)
}
