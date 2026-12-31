package muxado

import (
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"
)

// A write that cannot reach the transport before the stream's write deadline
// fails with a timeout.
func TestWriteDeadlineExpires(t *testing.T) {
	t.Parallel()
	trans := newStuckTransport() // never lets a write through
	sess := Client(trans, nil)
	defer func() { _ = sess.Close() }()

	for i := range 5 {
		str, err := sess.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(20 * time.Millisecond)
		if err := str.SetWriteDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		_, err = str.Write([]byte("hello"))
		if code, _ := GetError(err); code != WriteTimeout {
			t.Fatalf("write %d: got %v, want a write timeout", i, err)
		}
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("write %d: got %v, want it to be os.ErrDeadlineExceeded", i, err)
		}
		var netErr net.Error
		if !errors.As(err, &netErr) || !netErr.Timeout() {
			t.Fatalf("write %d: got %v, want a net.Error that is a timeout", i, err)
		}
		if now := time.Now(); now.Before(deadline) || now.Sub(deadline) > 5*time.Second {
			t.Fatalf("write %d: timed out %v after its deadline", i, now.Sub(deadline))
		}
	}
}

// Timers are reused between writes. One that fired for an earlier write must
// not make a later write, with time to spare, look as if it timed out.
func TestWriteDeadlineTimerReuse(t *testing.T) {
	// not parallel: this wants the timers that it puts in the pool back

	// fire some timers and return them to the pool, as timed out writes do
	trans := newStuckTransport()
	stuck := Client(trans, nil)
	defer func() { _ = stuck.Close() }()
	for range 8 {
		str, err := stuck.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		_ = str.SetWriteDeadline(time.Now().Add(time.Millisecond))
		if _, err := str.Write([]byte("x")); err == nil {
			t.Fatal("write to a stuck transport succeeded")
		}
	}

	c, s := net.Pipe()
	client, server := Client(c, nil), Server(s, nil)
	defer func() { _ = client.Close() }()
	defer func() { _ = server.Close() }()
	go func() {
		str, err := server.AcceptStream()
		if err != nil {
			return
		}
		_, _ = io.Copy(str, str)
	}()

	str, err := client.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	for i := range 2000 {
		if err := str.SetWriteDeadline(time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, err := str.Write(buf); err != nil {
			t.Fatalf("write %d with an hour to spare: %v", i, err)
		}
		if _, err := io.ReadFull(str, buf); err != nil {
			t.Fatal(err)
		}
	}
}

// stuckTransport is a transport whose writes never complete and on which
// nothing ever arrives, until it is closed.
type stuckTransport struct {
	closeOnce sync.Once
	closed    chan struct{}
}

func newStuckTransport() *stuckTransport {
	return &stuckTransport{closed: make(chan struct{})}
}

func (t *stuckTransport) Write(p []byte) (int, error) {
	<-t.closed
	return 0, io.ErrClosedPipe
}

func (t *stuckTransport) Read(p []byte) (int, error) {
	<-t.closed
	return 0, io.EOF
}

func (t *stuckTransport) Close() error {
	t.closeOnce.Do(func() { close(t.closed) })
	return nil
}
