package main

import (
	"context"
	"sync"
	"time"
)

const (
	// cameraLinger is how long the camera stays on after the last one who wanted a picture. It
	// was 10 seconds; with a check of the print every 12 the camera then hardly ever rested,
	// and its pictures cost the one processor time whether anyone looks at them or not.
	cameraLinger = 4 * time.Second
	// cameraStall: a camera that sent nothing for this long has stopped, and is started anew.
	cameraStall = 5 * time.Second
)

// condWait waits on a condition until ready says so, and gives up when the context ends. The
// caller holds the lock of the condition, as with Wait.
//
// A sync.Cond knows nothing of a context. Someone watching the camera who closed the page while
// no pictures came kept waiting for ever, and counted as a viewer for as long, which kept the
// camera from ever resting again.
func condWait(ctx context.Context, cond *sync.Cond, ready func() bool) bool {
	stop := context.AfterFunc(ctx, func() {
		// With the lock: the one who waits is then either before its check or inside Wait,
		// never between the two, where the call would be missed.
		cond.L.Lock()
		cond.Broadcast()
		cond.L.Unlock()
	})
	defer stop()
	for !ready() {
		if ctx.Err() != nil {
			return false
		}
		cond.Wait()
	}
	return true
}
