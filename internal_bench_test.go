package muxado

import (
	"bytes"
	"fmt"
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
			wg.Add(1)
			go func() {
				defer wg.Done()
				var r bytes.Reader
				for range produce {
					r.Reset(src)
					if _, err := buf.ReadFrom(&r); err != nil {
						return
					}
				}
			}()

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
