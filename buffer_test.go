package muxado

import (
	"bytes"
	"errors"
	"io"
	"os"
	"runtime"
	"testing"
	"testing/synctest"
	"time"
)

// Data arriving for a stream that can no longer accept it has to be consumed
// from the transport, but must not be buffered in memory to do so.
func TestInboundBufferDiscardsWithoutBuffering(t *testing.T) {
	var b inboundBuffer
	b.Init(0x40000)
	b.SetError(closeError)

	const frameSize = 1 << 20
	payload := make([]byte, frameSize)
	rd := bytes.NewReader(payload)
	lr := &io.LimitedReader{R: rd}
	discard := func() {
		rd.Reset(payload)
		lr.N = frameSize
		if _, err := b.ReadFrom(lr); err != errBufferClosed {
			t.Fatalf("ReadFrom = %v, want errBufferClosed", err)
		}
		if rd.Len() != 0 {
			t.Fatalf("%d bytes of the frame were left on the transport", rd.Len())
		}
	}

	// Count bytes rather than allocations: copying to io.Discard may take a
	// small scratch buffer from a pool that is not guaranteed to keep it (the
	// race detector drops pooled items on purpose). Buffering the frame costs
	// at least the frame's size every time.
	const runs = 20
	discard()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range runs {
		discard()
	}
	runtime.ReadMemStats(&after)
	if perRun := (after.TotalAlloc - before.TotalAlloc) / runs; perRun >= frameSize/8 {
		t.Fatalf("discarding a %d byte frame allocated %d bytes", frameSize, perRun)
	}
	if b.Len() != 0 {
		t.Fatalf("%d bytes buffered on a closed stream", b.Len())
	}
}

// The deadline timer fires at the deadline itself, when time.Until(deadline)
// is exactly zero. A Read woken then must return, not wait for a wakeup that
// never comes. testing/synctest makes the timer fire at that exact instant.
func TestInboundBufferReadDeadlineExactInstant(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var b inboundBuffer
		b.Init(0x40000)
		b.SetDeadline(time.Now().Add(time.Second))

		errc := make(chan error, 1)
		go func() {
			_, err := b.Read(make([]byte, 1))
			errc <- err
		}()

		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case err := <-errc:
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("Read = %v, want os.ErrDeadlineExceeded", err)
			}
		default:
			_ = b.Close()
			t.Fatalf("Read was still blocked after its deadline passed (it returned %v once closed)", <-errc)
		}
	})
}
