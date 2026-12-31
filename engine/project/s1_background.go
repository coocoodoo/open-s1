package project

import (
	"fmt"
	"runtime/debug"

	"k3c/common/logger"
)

// s1_background runs a long calculation in a goroutine of its own and waits
// for it without holding up the reactor: heaters and chips need an answer
// every second or so, and a calculation on this printer can take longer.
//
// The calculation must not touch the printer.  When it panics, the panic
// comes out here, where the command that asked for it can fail in the usual
// way; in its own goroutine it would end the whole program.
func s1_background(printer *Printer, work func() interface{}) interface{} {
	type result struct {
		value  interface{}
		failed interface{}
	}
	done := make(chan result, 1) // room for one: nobody has to be waiting
	go func() {
		var r result
		defer func() {
			if p := recover(); p != nil {
				logger.Error("calculation failed: ", p, string(debug.Stack()))
				r = result{failed: p}
			}
			done <- r
		}()
		r.value = work()
	}()
	reactor := printer.Get_reactor()
	for {
		select {
		case r := <-done:
			if r.failed != nil {
				panic(fmt.Errorf("The calculation failed: %v", r.failed))
			}
			return r.value
		default:
			reactor.Pause(reactor.Monotonic() + .05)
		}
	}
}
