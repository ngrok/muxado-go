package muxado

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.ngrok.com/muxado/v2/frame"
)

func BenchmarkInboundBuffer(b *testing.B) {
	sizes := []struct {
		name string
		size int
	}{
		{"64B", 64},
		{"1KB", 1024},
		{"32KB", 32 * 1024},
	}

	for _, tc := range sizes {
		b.Run(fmt.Sprintf("op=WriteRead/size=%s", tc.name), func(b *testing.B) {
			b.ReportAllocs()
			var buf inboundBuffer
			buf.Init(256 * 1024)
			src := make([]byte, tc.size)
			dst := make([]byte, tc.size)
			var r bytes.Reader
			b.SetBytes(int64(tc.size))

			for b.Loop() {
				r.Reset(src)
				if _, err := buf.ReadFrom(&r); err != nil {
					b.Fatal(err)
				}
				if _, err := buf.Read(dst); err != nil {
					b.Fatal(err)
				}
			}
		})
	}

	for _, tc := range []struct {
		name string
		size int
	}{
		{"1KB", 1024},
		{"32KB", 32 * 1024},
	} {
		b.Run(fmt.Sprintf("op=Concurrent/size=%s", tc.name), func(b *testing.B) {
			b.ReportAllocs()
			var buf inboundBuffer
			buf.Init(256 * 1024)
			src := make([]byte, tc.size)
			dst := make([]byte, tc.size)

			produce := make(chan struct{}, 1)
			var wg sync.WaitGroup
			wg.Go(func() {
				var r bytes.Reader
				for range produce {
					r.Reset(src)
					if _, err := buf.ReadFrom(&r); err != nil {
						return
					}
				}
			})

			b.Cleanup(func() {
				close(produce)
				_ = buf.Close()
				wg.Wait()
			})

			b.SetBytes(int64(tc.size))
			for b.Loop() {
				produce <- struct{}{}
				for read := 0; read < tc.size; {
					n, err := buf.Read(dst[read:])
					if err != nil {
						b.Fatal(err)
					}
					read += n
				}
			}
		})
	}

	b.Run("op=ReadWithDeadline/size=1KB", func(b *testing.B) {
		b.ReportAllocs()
		var buf inboundBuffer
		buf.Init(256 * 1024)
		buf.SetDeadline(time.Now().Add(time.Hour))
		b.Cleanup(func() { _ = buf.Close() })

		src := make([]byte, 1024)
		dst := make([]byte, 1024)
		var r bytes.Reader
		b.SetBytes(1024)

		for b.Loop() {
			r.Reset(src)
			if _, err := buf.ReadFrom(&r); err != nil {
				b.Fatal(err)
			}
			if _, err := buf.Read(dst); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// Decrement takes up to dec from the window, waiting for as long as it takes
// for some to be available. Streams wait through tryDecrement instead, so that
// they can wait on their deadline too; this is only for the benchmark below.
// Only one goroutine may wait at a time: the ready channel has one slot.
func (w *condWindow) Decrement(dec int) (int, error) {
	for {
		got, ready, err := w.tryDecrement(dec)
		if err != nil || got > 0 || dec == 0 {
			return got, err
		}
		<-ready
	}
}

func BenchmarkCondWindow(b *testing.B) {
	b.Run("op=DecInc", func(b *testing.B) {
		b.ReportAllocs()
		var w condWindow
		w.Init(256 * 1024)

		for b.Loop() {
			n, err := w.Decrement(1024)
			if err != nil {
				b.Fatal(err)
			}
			w.Increment(n)
		}
	})

	b.Run("op=Parallel", func(b *testing.B) {
		b.ReportAllocs()
		var w condWindow
		w.Init(256 * 1024)

		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				n, err := w.Decrement(1024)
				if err != nil {
					b.Errorf("Decrement failed: %v", err)
					return
				}
				w.Increment(n)
			}
		})
	})
}

func BenchmarkStreamMap(b *testing.B) {
	for _, count := range []int{16, 256, 1024} {
		b.Run(fmt.Sprintf("op=Get/streams=%d", count), func(b *testing.B) {
			b.ReportAllocs()
			m := newStreamMap()
			ids := make([]frame.StreamId, count)
			for i := range count {
				id := frame.StreamId(2*i + 1)
				ids[i] = id
				m.Set(id, &fakeStream{streamId: id})
			}

			var idx int
			mask := count - 1
			for b.Loop() {
				if _, ok := m.Get(ids[idx&mask]); !ok {
					b.Fatal("stream not found")
				}
				idx++
			}
		})
	}

	b.Run("op=GetParallel/streams=256", func(b *testing.B) {
		b.ReportAllocs()
		const count = 256
		m := newStreamMap()
		ids := make([]frame.StreamId, count)
		for i := range count {
			id := frame.StreamId(2*i + 1)
			ids[i] = id
			m.Set(id, &fakeStream{streamId: id})
		}

		b.RunParallel(func(pb *testing.PB) {
			var idx int
			for pb.Next() {
				if _, ok := m.Get(ids[idx&(count-1)]); !ok {
					b.Errorf("stream not found")
					return
				}
				idx++
			}
		})
	})

	b.Run("op=SetDelete/streams=256", func(b *testing.B) {
		b.ReportAllocs()
		const baseCount = 256
		m := newStreamMap()
		for i := range baseCount {
			id := frame.StreamId(2*i + 1)
			m.Set(id, &fakeStream{streamId: id})
		}
		var nextID atomic.Uint32
		nextID.Store(uint32(2*baseCount + 1))
		str := &fakeStream{}

		for b.Loop() {
			id := frame.StreamId(nextID.Add(2))
			if !m.Set(id, str) {
				b.Fatal("Set returned false")
			}
			m.Delete(id)
		}
	})
}

// onlyReader hides everything but Read, so that a reader cannot be
// type-asserted to a faster interface such as io.WriterTo.
type onlyReader struct{ io.Reader }

// BenchmarkDiscardOnClosedStream measures what it costs a stream's buffer to
// take in a DATA frame once the stream has failed: the path for DATA that
// arrives on a stream after it was reset, while the stream stays in the
// session's map for resetRemoveDelay. (After a local Close the stream leaves
// the map at once, and the session discards later DATA itself.)
func BenchmarkDiscardOnClosedStream(b *testing.B) {
	var buf inboundBuffer
	buf.Init(0x40000)
	buf.SetError(closeError)
	const frameSize = 32 * 1024
	payload := make([]byte, frameSize)
	rd := bytes.NewReader(payload)
	lr := &io.LimitedReader{R: onlyReader{rd}}
	b.SetBytes(frameSize)
	b.ReportAllocs()
	for b.Loop() {
		rd.Reset(payload)
		lr.N = frameSize
		_, _ = buf.ReadFrom(lr)
	}
}

// BenchmarkWindowOverflow measures what it costs to receive a DATA frame that
// does not fit in the stream's window: a 1 MB frame against the default 256 KB
// window. One op is one such frame on a fresh stream.
func BenchmarkWindowOverflow(b *testing.B) {
	const frameSize = 1 << 20
	payload := make([]byte, frameSize)
	rd := bytes.NewReader(payload)
	lr := &io.LimitedReader{R: onlyReader{rd}}
	b.SetBytes(frameSize)
	b.ReportAllocs()
	for b.Loop() {
		var buf inboundBuffer
		buf.Init(0x40000)
		rd.Reset(payload)
		lr.N = frameSize
		if _, err := buf.ReadFrom(lr); err != errBufferFull {
			b.Fatalf("ReadFrom = %v, want errBufferFull", err)
		}
	}
}

// BenchmarkSessionIdleStreamMemory measures the heap a stream keeps after it
// has received a payload and the application has read all of it: what a
// long-lived, mostly idle stream costs. Each op opens 100 streams over
// loopback TCP, sends size bytes on each and reads them on the server.
// retained-B/stream-pair is the live heap growth while those streams stay
// open, divided by their number; it counts both ends of each stream, though
// the receiving (server) end holds nearly all of it.
func BenchmarkSessionIdleStreamMemory(b *testing.B) {
	for _, size := range []int{1 << 10, 64 << 10, 256 << 10} {
		b.Run(fmt.Sprintf("size=%d", size), func(b *testing.B) {
			client, server := internalBenchSessions(b)
			accepted := make(chan Stream)
			go func() {
				for {
					str, err := server.AcceptStream()
					if err != nil {
						return
					}
					accepted <- str
				}
			}()

			const streams = 100
			payload := make([]byte, size)
			buf := make([]byte, size)
			clientStrs := make([]Stream, streams)
			serverStrs := make([]Stream, streams)
			var retained int64

			b.ReportAllocs()
			for b.Loop() {
				before := liveHeap()
				for i := range streams {
					str, err := client.OpenStream()
					if err != nil {
						b.Fatal(err)
					}
					if _, err := str.Write(payload); err != nil {
						b.Fatal(err)
					}
					clientStrs[i] = str
					serverStrs[i] = <-accepted
					if _, err := io.ReadFull(serverStrs[i], buf); err != nil {
						b.Fatal(err)
					}
				}
				retained += liveHeap() - before
				for i := range streams {
					_ = clientStrs[i].Close()
					_ = serverStrs[i].Close()
				}
				clear(clientStrs)
				clear(serverStrs)
				// let both sides finish closing, so that the next "before"
				// doesn't include this iteration's streams
				waitNoStreams(b, client)
				waitNoStreams(b, server)
			}
			b.ReportMetric(float64(retained)/float64(b.N*streams), "retained-B/stream-pair")
		})
	}
}

// internalBenchSessions returns a client and server session over loopback
// TCP with the default Config, closed when the benchmark ends.
func internalBenchSessions(b *testing.B) (client, server Session) {
	b.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, _ := l.Accept()
		accepted <- c
	}()
	c, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		b.Fatal(err)
	}
	s := <-accepted
	if s == nil {
		b.Fatal("accept failed")
	}
	client, server = Client(c, nil), Server(s, nil)
	b.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	return client, server
}

// liveHeap returns the live heap after a full GC.
func liveHeap() int64 {
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return int64(ms.HeapAlloc)
}

// waitNoStreams waits until sess no longer tracks any streams.
func waitNoStreams(b *testing.B, sess Session) {
	b.Helper()
	m := sess.(*session).streams
	for deadline := time.Now().Add(5 * time.Second); ; {
		m.RLock()
		n := len(m.table)
		m.RUnlock()
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			b.Fatalf("%d streams still open", n)
		}
		time.Sleep(100 * time.Microsecond)
	}
}
