package muxado

import (
	"fmt"
	"io"
	"net"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"golang.ngrok.com/muxado/v2/frame"
)

// TestHeartbeatAfterTimeout verifies that a late heartbeat rearms the watchdog
// after the previous timer expiration has already been consumed.
func TestHeartbeatAfterTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		events := make(chan bool, 1)
		hb := NewHeartbeat(nil, func(_ time.Duration, timeout bool) {
			events <- timeout
		}, &HeartbeatConfig{Interval: time.Second})
		defer close(hb.closed)

		mark := make(chan time.Duration)
		go hb.check(mark)

		if !<-events {
			t.Fatal("expected initial heartbeat timeout")
		}

		mark <- time.Millisecond
		if <-events {
			t.Fatal("expected successful late heartbeat")
		}

		if !<-events {
			t.Fatal("expected heartbeat timeout after timer reset")
		}
	})
}

// TestHeartbeatFast is a regression test for a 0ms
// timeout being detectable
func TestHeartbeatFast(t *testing.T) {
	ctx := t.Context()

	client, serv := net.Pipe()
	stopServerHBs := make(chan struct{})
	go func() {
		sess := Server(serv, nil)
		typed := NewTypedStreamSession(sess)
		hb := NewHeartbeat(typed, func(d time.Duration, timeout bool) {
			if timeout {
				panic("timeout")
			}
		}, &HeartbeatConfig{
			Interval:  5 * time.Millisecond,
			Tolerance: 100 * time.Millisecond,
			Type:      defaultStreamType,
		})
		str, err := hb.AcceptTypedStream()
		if err != nil {
			panic(err)
		}
		<-stopServerHBs
		_ = str.Close()

		<-ctx.Done()
		_ = sess.Close()
	}()

	clientSess := Client(client, nil)
	clientTyped := NewTypedStreamSession(clientSess)
	hb := NewHeartbeat(clientTyped, func(d time.Duration, timeout bool) {
		if timeout {
			panic("timeout")
		}
	}, &HeartbeatConfig{
		Interval:  5 * time.Millisecond,
		Tolerance: 500 * time.Millisecond,
		Type:      defaultStreamType,
	})
	hb.Start()

	for range 10 {
		_, ok := hb.Beat()
		if !ok {
			t.Fatal("beat failed")
		}
	}

}

// heartbeatPair starts a heartbeat on each end of a session over net.Pipe.
// Each side accepts in the background so that the remote's heartbeat stream
// reaches its responder.
func heartbeatPair(t *testing.T, cfg *HeartbeatConfig) (client, server *Heartbeat) {
	t.Helper()
	cc, sc := net.Pipe()
	noop := func(time.Duration, bool) {}
	client = NewHeartbeat(NewTypedStreamSession(Client(cc, nil)), noop, cfg)
	server = NewHeartbeat(NewTypedStreamSession(Server(sc, nil)), noop, cfg)
	for _, hb := range []*Heartbeat{client, server} {
		go func() {
			for {
				if _, err := hb.AcceptTypedStream(); err != nil {
					return
				}
			}
		}()
		hb.Start()
	}
	return client, server
}

// heartbeatGoroutines counts the goroutines running methods of the given
// heartbeats, by finding each one's address as the receiver in a stack dump.
// (These tests can't use testing/synctest: muxado pools channels and timers
// across sessions, which a synctest bubble does not allow.)
func heartbeatGoroutines(hbs ...*Heartbeat) int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	count := 0
	for g := range strings.SplitSeq(string(buf), "\n\n") {
		for _, hb := range hbs {
			if strings.Contains(g, "muxado/v2.(*Heartbeat)") &&
				strings.Contains(g, fmt.Sprintf("(%p", hb)) {
				count++
				break
			}
		}
	}
	return count
}

// waitFor polls cond for up to 5 seconds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

var fastHeartbeat = &HeartbeatConfig{Interval: 5 * time.Millisecond, Tolerance: 50 * time.Millisecond, Type: defaultStreamType}

// Closing the session under a heartbeat, without calling Heartbeat.Close,
// used to leave the heartbeat's check goroutine waiting for ever.
func TestHeartbeatGoroutinesEndWithSession(t *testing.T) {
	client, server := heartbeatPair(t, fastHeartbeat)
	waitFor(t, "heartbeats to start", func() bool { return heartbeatGoroutines(client, server) >= 4 })
	time.Sleep(50 * time.Millisecond)

	_ = client.TypedStreamSession.Close()
	_ = server.TypedStreamSession.Close()
	waitFor(t, "heartbeat goroutines to exit", func() bool { return heartbeatGoroutines(client, server) == 0 })
}

// Heartbeat.Close stops the heartbeat even when it is called while a beat is
// on its way back, and calling it twice is harmless.
func TestHeartbeatCloseEndsGoroutines(t *testing.T) {
	client, server := heartbeatPair(t, fastHeartbeat)
	waitFor(t, "heartbeats to start", func() bool { return heartbeatGoroutines(client, server) >= 4 })
	time.Sleep(50 * time.Millisecond)

	_ = client.Close()
	_ = client.Close()
	_ = server.Close()
	waitFor(t, "heartbeat goroutines to exit", func() bool { return heartbeatGoroutines(client, server) == 0 })
}

// When the remote closes its heartbeat stream, the responder closes ours, so
// the stream doesn't stay in the session until the session ends.
func TestHeartbeatResponderClosesStream(t *testing.T) {
	cc, sc := net.Pipe()
	client := NewTypedStreamSession(Client(cc, nil))
	serverSess := Server(sc, nil)
	server := NewHeartbeat(NewTypedStreamSession(serverSess), func(time.Duration, bool) {}, nil)
	go func() { _, _ = server.AcceptTypedStream() }()
	defer func() { _ = client.Close() }()
	defer func() { _ = server.Close() }()

	str, err := client.OpenTypedStream(defaultStreamType)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := str.Write([]byte{1, 2, 3, 4}); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(str, buf); err != nil {
		t.Fatal(err)
	}
	_ = str.Close()

	waitFor(t, "the responder's stream to be removed", func() bool {
		_, ok := serverSess.(*session).streams.Get(frame.StreamId(str.Id()))
		return !ok
	})
}

// Beat reads the tolerance while SetTolerance may change it. Run with -race.
func TestHeartbeatBeatWhileSettingTolerance(t *testing.T) {
	client, server := heartbeatPair(t, fastHeartbeat)
	defer func() { _ = client.Close() }()
	defer func() { _ = server.Close() }()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 100 {
			client.SetTolerance(time.Second)
		}
	}()
	if _, ok := client.Beat(); !ok {
		t.Fatal("on-demand heartbeat timed out")
	}
	<-done
}

// When the heartbeat stream fails while the session lives on (here the
// remote closes it after one beat), the requester stops. The heartbeat must
// still report the missed beat as a timeout, as it always has: callers tear
// the session down on it.
func TestHeartbeatTimesOutWhenStreamFails(t *testing.T) {
	cc, sc := net.Pipe()
	clientSess := Client(cc, nil)
	serverSess := NewTypedStreamSession(Server(sc, nil))
	defer func() { _ = clientSess.Close() }()
	defer func() { _ = serverSess.Close() }()

	// The server answers one beat, then closes the heartbeat stream.
	go func() {
		str, err := serverSess.AcceptTypedStream()
		if err != nil {
			return
		}
		buf := make([]byte, 4)
		if _, err := io.ReadFull(str, buf); err == nil {
			_, _ = str.Write(buf)
		}
		_ = str.Close()
	}()

	timeouts := make(chan struct{}, 8)
	beats := make(chan struct{}, 8)
	hb := NewHeartbeat(NewTypedStreamSession(clientSess), func(_ time.Duration, timeout bool) {
		if timeout {
			timeouts <- struct{}{}
		} else {
			beats <- struct{}{}
		}
	}, fastHeartbeat)
	hb.Start()

	select {
	case <-beats:
	case <-time.After(5 * time.Second):
		t.Fatal("no heartbeat")
	}
	select {
	case <-timeouts:
	case <-time.After(5 * time.Second):
		t.Fatal("no timeout reported after the heartbeat stream failed")
	}
	waitFor(t, "the heartbeat's goroutines to exit", func() bool { return heartbeatGoroutines(hb) == 0 })
}
