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
	// cameraSettle is how long the pictures of a camera that just woke are held back. Measured on
	// the printer on 2026-12-28: the first picture after a long rest was far too bright (226 of
	// 255 on average, against 53 two seconds later), and for two seconds the pictures are soft,
	// 150 KB growing to 245 KB. A timelapse and the check of the print take one picture and let
	// the camera rest again, so these were the only pictures they ever got.
	cameraSettle = 2 * time.Second
	// snapshotWait is how long someone who asks for one picture waits for it: the camera wakes,
	// settles, and has room for a slow start.
	snapshotWait = 6 * time.Second
)

// cameraSettled reports whether a picture taken at now, by a camera that woke at woke, may be
// shown to anyone.
func cameraSettled(woke, now time.Time) bool {
	return now.Sub(woke) >= cameraSettle
}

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
