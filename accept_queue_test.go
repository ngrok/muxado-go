package muxado

import (
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.ngrok.com/muxado/v2/frame"
)

func TestAcceptQueueOrderAndLimit(t *testing.T) {
	t.Parallel()
	q := newAcceptQueue(3)
	strs := make([]streamPrivate, 5)
	for i := range strs {
		strs[i] = &fakeStream{streamId: frame.StreamId(i)}
	}

	if _, ok := q.pop(); ok {
		t.Fatal("pop from an empty queue succeeded")
	}
	for i := range 3 {
		if !q.push(strs[i]) {
			t.Fatalf("push %d refused below the limit", i)
		}
	}
	if q.push(strs[3]) {
		t.Fatal("push accepted beyond the limit")
	}
	if got, _ := q.pop(); got != strs[0] {
		t.Fatalf("popped stream %d, want 0", got.Id())
	}
	// room again
	if !q.push(strs[3]) {
		t.Fatal("push refused after a pop made room")
	}
	if q.push(strs[4]) {
		t.Fatal("push accepted beyond the limit")
	}
	for _, want := range strs[1:4] {
		got, ok := q.pop()
		if !ok || got != want {
			t.Fatalf("popped %v, %v; want stream %d", got, ok, want.Id())
		}
	}
	if _, ok := q.pop(); ok {
		t.Fatal("pop from a drained queue succeeded")
	}

	// a burst's worth of space is given back once it has been accepted
	big := newAcceptQueue(1000)
	for range 1000 {
		big.push(strs[0])
	}
	for range 1000 {
		big.pop()
	}
	if cap(big.items) > acceptQueueKeep {
		t.Fatalf("drained queue still holds room for %d streams", cap(big.items))
	}
}

// Streams move through the queue in order under a mix of pushes and pops
// that makes it wrap, compact and grow.
func TestAcceptQueueChurn(t *testing.T) {
	t.Parallel()
	q := newAcceptQueue(50)
	next, want := 0, 0
	for round := range 2000 {
		for i := 0; i < 1+round%7; i++ {
			if q.push(&fakeStream{streamId: frame.StreamId(next)}) {
				next++
			} else if next-want != 50 {
				t.Fatalf("push refused with %d queued, limit is 50", next-want)
			}
		}
		for i := 0; i < 1+round%5; i++ {
			str, ok := q.pop()
			if !ok {
				if next != want {
					t.Fatalf("pop found nothing with %d queued", next-want)
				}
				break
			}
			if int(str.Id()) != want {
				t.Fatalf("popped stream %d, want %d", str.Id(), want)
			}
			want++
		}
	}
}

// Every stream pushed is accepted exactly once, however many goroutines are
// accepting, and none of them is left asleep while streams are waiting.
func TestAcceptConcurrent(t *testing.T) {
	t.Parallel()
	local, remote := newFakeConnPair()
	remote.Discard()
	sess := Server(local, &Config{newStream: newFakeStream, AcceptBacklog: 4}).(*session)

	const acceptors, total = 8, 20000
	seen := make([]atomic.Int32, total)
	var accepted atomic.Int32
	var wg sync.WaitGroup
	for range acceptors {
		wg.Go(func() {
			for {
				str, err := sess.AcceptStream()
				if err != nil {
					return
				}
				seen[str.Id()].Add(1)
				accepted.Add(1)
			}
		})
	}

	for i := range total {
		str := &fakeStream{streamId: frame.StreamId(i)}
		for !sess.accept.push(str) {
			time.Sleep(10 * time.Microsecond)
		}
	}

	deadline := time.Now().Add(20 * time.Second)
	for accepted.Load() != total {
		if time.Now().After(deadline) {
			t.Fatalf("only %d of %d streams were accepted: an acceptor missed a wakeup", accepted.Load(), total)
		}
		time.Sleep(time.Millisecond)
	}
	_ = sess.Close()
	wg.Wait() // every acceptor must return once the session is closed
	for i := range seen {
		if n := seen[i].Load(); n != 1 {
			t.Fatalf("stream %d was accepted %d times", i, n)
		}
	}
}

// Streams beyond the accept backlog are refused with ACCEPT_QUEUE_FULL, and
// the ones within it are still delivered in order.
func TestAcceptBacklogOverflow(t *testing.T) {
	t.Parallel()
	local, remote := newFakeConnPair()
	sess := Server(local, &Config{AcceptBacklog: 2})
	defer func() { _ = sess.Close() }()
	fr := frame.NewFramer(remote, remote)

	go func() {
		for _, id := range []frame.StreamId{1, 3, 5} {
			f := new(frame.Data)
			if err := f.Pack(id, []byte("hi"), false, true); err != nil {
				panic(err)
			}
			if err := fr.WriteFrame(f); err != nil {
				panic(err)
			}
		}
	}()

	f, err := fr.ReadFrame()
	if err != nil {
		t.Fatal(err)
	}
	rst, ok := f.(*frame.Rst)
	if !ok || rst.StreamId() != 5 || ErrorCode(rst.ErrorCode()) != AcceptQueueFull {
		t.Fatalf("got %v, want RST of stream 5 with ACCEPT_QUEUE_FULL", f)
	}
	for _, want := range []uint32{1, 3} {
		str, err := sess.AcceptStream()
		if err != nil {
			t.Fatal(err)
		}
		if str.Id() != want {
			t.Fatalf("accepted stream %d, want %d", str.Id(), want)
		}
	}
}

// Accept reports the session's error once it is closed, including to a
// caller that was already waiting.
func TestAcceptAfterClose(t *testing.T) {
	t.Parallel()
	local, remote := newFakeConnPair()
	remote.Discard()
	sess := Server(local, nil)

	errc := make(chan error, 1)
	go func() {
		_, err := sess.AcceptStream()
		errc <- err
	}()
	time.Sleep(20 * time.Millisecond) // let it block
	_ = sess.Close()
	select {
	case err := <-errc:
		if code, _ := GetError(err); code != SessionClosed {
			t.Fatalf("waiting Accept returned %v, want session closed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Accept did not return when the session was closed")
	}
	if _, err := sess.AcceptStream(); err == nil {
		t.Fatal("Accept on a closed session succeeded")
	}
}

// A stream that is refused because the accept queue is full must not stay
// registered with the session: nothing would ever remove it.
func TestRefusedStreamsAreNotLeaked(t *testing.T) {
	t.Parallel()
	local, remote := newFakeConnPair()
	sess := Server(local, &Config{AcceptBacklog: 1}).(*session)
	defer func() { _ = sess.Close() }()
	fr := frame.NewFramer(remote, remote)
	// Without the fix nothing answers the late data below and ReadFrame
	// would wait for ever: fail in seconds instead.
	watchdog := time.AfterFunc(5*time.Second, func() { _ = remote.Close() })
	defer watchdog.Stop()

	const refused = 20
	go func() {
		// stream 1 fills the queue, the rest are refused
		for i := 0; i <= refused; i++ {
			f := new(frame.Data)
			if err := f.Pack(frame.StreamId(1+2*i), make([]byte, 1000), false, true); err != nil {
				panic(err)
			}
			if err := fr.WriteFrame(f); err != nil {
				return
			}
		}
		// a ping of sorts: data for a refused stream, which no longer exists
		f := new(frame.Data)
		if err := f.Pack(3, []byte("late"), false, false); err != nil {
			panic(err)
		}
		_ = fr.WriteFrame(f)
	}()

	for i := 1; i <= refused; i++ {
		f, err := fr.ReadFrame()
		if err != nil {
			t.Fatal(err)
		}
		rst, ok := f.(*frame.Rst)
		if !ok || rst.StreamId() != frame.StreamId(1+2*i) || ErrorCode(rst.ErrorCode()) != AcceptQueueFull {
			t.Fatalf("got %v, want RST of stream %d with ACCEPT_QUEUE_FULL", f, 1+2*i)
		}
	}
	// the late data is answered like data for any stream that is gone
	f, err := fr.ReadFrame()
	if err != nil {
		t.Fatal(err)
	}
	if rst, ok := f.(*frame.Rst); !ok || rst.StreamId() != 3 || ErrorCode(rst.ErrorCode()) != StreamClosed {
		t.Fatalf("got %v, want RST of stream 3 with STREAM_CLOSED", f)
	}

	sess.streams.RLock()
	n := len(sess.streams.table)
	sess.streams.RUnlock()
	if n != 1 {
		t.Fatalf("session holds %d streams, want only the 1 that is waiting to be accepted", n)
	}

	// the stream that did fit is intact
	str, err := sess.AcceptStream()
	if err != nil {
		t.Fatal(err)
	}
	if n, err := io.ReadFull(str, make([]byte, 1000)); n != 1000 || err != nil {
		t.Fatalf("read %d, %v from the accepted stream", n, err)
	}
}
