package muxado

import (
	"sync"
)

type windowManager interface {
	Increment(int)
	SetError(error)
}

// condWindow is a stream's send window: how many more bytes the remote has
// said it will accept.
//
// It never blocks while holding its lock. A writer takes window with
// tryDecrement and, when there is none, waits on the channel that it returns
// outside of the lock, together with whatever else it is waiting for (its
// write deadline).
type condWindow struct {
	mu    sync.Mutex
	val   int
	err   error
	ready chan struct{} // signalled when val or err changes; made on first wait
}

func (w *condWindow) Init(initialSize int) {
	w.val = initialSize
}

func (w *condWindow) signalLocked() {
	if w.ready != nil {
		select {
		case w.ready <- struct{}{}:
		default:
		}
	}
}

func (w *condWindow) Increment(inc int) {
	w.mu.Lock()
	w.val += inc
	w.signalLocked()
	w.mu.Unlock()
}

func (w *condWindow) SetError(err error) {
	w.mu.Lock()
	w.err = err
	w.signalLocked()
	w.mu.Unlock()
}

// poke wakes a writer waiting for window without changing anything, so that
// it re-checks whatever else it is waiting on. A writer that has not yet
// asked for a ready channel is not woken; it must check those other
// conditions after tryDecrement has returned a channel, not before.
func (w *condWindow) poke() {
	w.mu.Lock()
	w.signalLocked()
	w.mu.Unlock()
}

// tryDecrement takes up to dec from the window without blocking. If the
// window is empty it returns got == 0 and a channel that is signalled when
// that may have changed. Only one writer at a time may wait on it.
func (w *condWindow) tryDecrement(dec int) (got int, ready <-chan struct{}, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if dec == 0 {
		// an empty frame (a bare FIN) needs no window, and is not refused by
		// a closed one
		return 0, nil, nil
	}
	if w.err != nil {
		return 0, nil, w.err
	}
	if w.val > 0 {
		got = min(dec, w.val)
		w.val -= got
		return got, nil, nil
	}
	if w.ready == nil {
		w.ready = make(chan struct{}, 1)
	}
	return 0, w.ready, nil
}
