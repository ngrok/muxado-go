package muxado

import (
	"bytes"
	"io"
	"runtime"
	"testing"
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
