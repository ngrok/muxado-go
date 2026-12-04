package muxado

import "sync"

// acceptQueueKeep is how many slots of an emptied acceptQueue are kept for
// the next streams to arrive, so that a steady trickle does not allocate.
const acceptQueueKeep = 8

// acceptQueue holds the streams opened by the remote that the application
// has not accepted yet, oldest first, up to a fixed limit.
//
// It does what a buffered channel of streams would, except that it takes
// memory for the streams that are actually waiting and not for the limit: a
// channel with room for the default backlog of 128 costs 2.4KB per session,
// almost always to hold nothing.
type acceptQueue struct {
	mu    sync.Mutex
	items []streamPrivate // the queue is items[head:]
	head  int
	limit int

	// ready has a token in it whenever the queue may have gone from empty to
	// non-empty since a waiter last looked. A waiter that takes the token and
	// leaves streams behind puts it back for the next one.
	ready chan struct{}
}

func newAcceptQueue(limit int) *acceptQueue {
	return &acceptQueue{
		limit: limit,
		ready: make(chan struct{}, 1),
	}
}

// push adds str to the back of the queue. It returns false, without adding
// it, if the queue is at its limit.
func (q *acceptQueue) push(str streamPrivate) bool {
	q.mu.Lock()
	if len(q.items)-q.head >= q.limit {
		q.mu.Unlock()
		return false
	}
	if waiting := len(q.items) - q.head; len(q.items) == cap(q.items) && q.head > 0 && q.head >= waiting {
		// reuse the space of streams already accepted before growing. Only
		// do it once that space is at least as large as what has to move,
		// so the copying costs no more than the pops that made room for it.
		n := copy(q.items, q.items[q.head:])
		clear(q.items[n:])
		q.items = q.items[:n]
		q.head = 0
	}
	q.items = append(q.items, str)
	q.mu.Unlock()
	q.wake()
	return true
}

// pop removes and returns the stream at the front of the queue, if any.
func (q *acceptQueue) pop() (str streamPrivate, ok bool) {
	q.mu.Lock()
	if q.head == len(q.items) {
		q.mu.Unlock()
		return nil, false
	}
	str = q.items[q.head]
	q.items[q.head] = nil
	q.head++
	more := q.head < len(q.items)
	if !more {
		q.head = 0
		if cap(q.items) > acceptQueueKeep {
			// don't hold on to the space that a burst needed
			q.items = nil
		} else {
			q.items = q.items[:0]
		}
	}
	q.mu.Unlock()
	if more {
		// there may be another waiter, and the token that woke this one is
		// the only one there was
		q.wake()
	}
	return str, true
}

// wake makes sure there is a token for a waiter to find.
func (q *acceptQueue) wake() {
	select {
	case q.ready <- struct{}{}:
	default:
	}
}
