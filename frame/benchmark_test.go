package frame

import (
	"bytes"
	"fmt"
	"io"
	"testing"
)

var dataPayloadSizes = []struct {
	name string
	size int
}{
	{"0B", 0},
	{"64B", 64},
	{"1KB", 1024},
	{"32KB", 32 * 1024},
}

var benchGoAwayDebug = []byte("no error")

func BenchmarkFramerWrite(b *testing.B) {
	for _, tc := range dataPayloadSizes {
		b.Run(fmt.Sprintf("frame=DATA/size=%s", tc.name), func(b *testing.B) {
			b.ReportAllocs()
			payload := make([]byte, tc.size)
			fr := NewFramer(nil, io.Discard)
			var f Data
			b.SetBytes(int64(headerSize + tc.size))

			for b.Loop() {
				if err := f.Pack(1, payload, false, false); err != nil {
					b.Fatal(err)
				}
				if err := fr.WriteFrame(&f); err != nil {
					b.Fatal(err)
				}
			}
		})
	}

	b.Run("frame=WNDINC", func(b *testing.B) {
		b.ReportAllocs()
		fr := NewFramer(nil, io.Discard)
		var f WndInc
		b.SetBytes(headerSize + wndIncFrameLength)

		for b.Loop() {
			if err := f.Pack(1, 32*1024); err != nil {
				b.Fatal(err)
			}
			if err := fr.WriteFrame(&f); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("frame=RST", func(b *testing.B) {
		b.ReportAllocs()
		fr := NewFramer(nil, io.Discard)
		var f Rst
		b.SetBytes(headerSize + rstFrameLength)

		for b.Loop() {
			if err := f.Pack(1, 0x1); err != nil {
				b.Fatal(err)
			}
			if err := fr.WriteFrame(&f); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("frame=GOAWAY", func(b *testing.B) {
		b.ReportAllocs()
		fr := NewFramer(nil, io.Discard)
		var f GoAway
		b.SetBytes(int64(headerSize + goAwayFrameLength + len(benchGoAwayDebug)))

		for b.Loop() {
			if err := f.Pack(100, 0, benchGoAwayDebug); err != nil {
				b.Fatal(err)
			}
			if err := fr.WriteFrame(&f); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkFramerRead(b *testing.B) {
	for _, tc := range dataPayloadSizes {
		b.Run(fmt.Sprintf("frame=DATA/size=%s", tc.name), func(b *testing.B) {
			b.ReportAllocs()
			payload := make([]byte, tc.size)
			var encoded bytes.Buffer
			var df Data
			if err := df.Pack(1, payload, false, false); err != nil {
				b.Fatal(err)
			}
			if err := NewFramer(nil, &encoded).WriteFrame(&df); err != nil {
				b.Fatal(err)
			}
			wire := encoded.Bytes()
			scratch := make([]byte, tc.size)

			var r bytes.Reader
			fr := NewFramer(&r, nil)
			b.SetBytes(int64(len(wire)))

			for b.Loop() {
				r.Reset(wire)
				f, err := fr.ReadFrame()
				if err != nil {
					b.Fatal(err)
				}
				if tc.size > 0 {
					if _, err := io.ReadFull(f.(*Data).Reader(), scratch); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}

	b.Run("frame=WNDINC", func(b *testing.B) {
		b.ReportAllocs()
		var encoded bytes.Buffer
		var wf WndInc
		if err := wf.Pack(1, 32*1024); err != nil {
			b.Fatal(err)
		}
		if err := NewFramer(nil, &encoded).WriteFrame(&wf); err != nil {
			b.Fatal(err)
		}
		wire := encoded.Bytes()

		var r bytes.Reader
		fr := NewFramer(&r, nil)
		b.SetBytes(int64(len(wire)))

		for b.Loop() {
			r.Reset(wire)
			if _, err := fr.ReadFrame(); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("frame=RST", func(b *testing.B) {
		b.ReportAllocs()
		var encoded bytes.Buffer
		var rf Rst
		if err := rf.Pack(1, 0x1); err != nil {
			b.Fatal(err)
		}
		if err := NewFramer(nil, &encoded).WriteFrame(&rf); err != nil {
			b.Fatal(err)
		}
		wire := encoded.Bytes()

		var r bytes.Reader
		fr := NewFramer(&r, nil)
		b.SetBytes(int64(len(wire)))

		for b.Loop() {
			r.Reset(wire)
			if _, err := fr.ReadFrame(); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("frame=GOAWAY", func(b *testing.B) {
		b.ReportAllocs()
		var encoded bytes.Buffer
		var gf GoAway
		if err := gf.Pack(100, 0, benchGoAwayDebug); err != nil {
			b.Fatal(err)
		}
		if err := NewFramer(nil, &encoded).WriteFrame(&gf); err != nil {
			b.Fatal(err)
		}
		wire := encoded.Bytes()
		scratch := make([]byte, len(benchGoAwayDebug))

		var r bytes.Reader
		fr := NewFramer(&r, nil)
		b.SetBytes(int64(len(wire)))

		for b.Loop() {
			r.Reset(wire)
			f, err := fr.ReadFrame()
			if err != nil {
				b.Fatal(err)
			}
			if _, err := io.ReadFull(f.(*GoAway).Debug(), scratch); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkFramerRoundTrip(b *testing.B) {
	roundTripSizes := []struct {
		name string
		size int
	}{
		{"64B", 64},
		{"1KB", 1024},
		{"32KB", 32 * 1024},
	}

	for _, tc := range roundTripSizes {
		b.Run(fmt.Sprintf("frame=DATA/size=%s", tc.name), func(b *testing.B) {
			b.ReportAllocs()
			payload := make([]byte, tc.size)
			scratch := make([]byte, tc.size)
			buf := bytes.NewBuffer(make([]byte, 0, headerSize+tc.size))
			fr := NewFramer(buf, buf)
			var wf Data
			b.SetBytes(int64(headerSize + tc.size))

			for b.Loop() {
				buf.Reset()
				if err := wf.Pack(1, payload, false, false); err != nil {
					b.Fatal(err)
				}
				if err := fr.WriteFrame(&wf); err != nil {
					b.Fatal(err)
				}
				rf, err := fr.ReadFrame()
				if err != nil {
					b.Fatal(err)
				}
				if _, err := io.ReadFull(rf.(*Data).Reader(), scratch); err != nil {
					b.Fatal(err)
				}
			}
		})
	}

	b.Run("frame=WNDINC", func(b *testing.B) {
		b.ReportAllocs()
		buf := bytes.NewBuffer(make([]byte, 0, headerSize+wndIncFrameLength))
		fr := NewFramer(buf, buf)
		var wf WndInc
		b.SetBytes(headerSize + wndIncFrameLength)

		for b.Loop() {
			buf.Reset()
			if err := wf.Pack(1, 32*1024); err != nil {
				b.Fatal(err)
			}
			if err := fr.WriteFrame(&wf); err != nil {
				b.Fatal(err)
			}
			if _, err := fr.ReadFrame(); err != nil {
				b.Fatal(err)
			}
		}
	})
}
