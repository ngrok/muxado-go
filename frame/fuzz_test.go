package frame

import (
	"bytes"
	"io"
	"testing"
)

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func fuzzSeeds(f *testing.F) {
	frames := [][]byte{
		{0, 0, 3, 0x13, 0, 0, 0, 3, 'a', 'b', 'c'},                     // DATA SYN|FIN
		{0, 0, 0, 0x11, 0, 0, 0, 3},                                    // empty DATA FIN
		{0, 0, 4, 0x00, 0, 0, 0, 3, 0, 0, 0, 6},                        // RST
		{0, 0, 4, 0x20, 0, 0, 0, 3, 0, 0, 0x10, 0},                     // WNDINC
		{0, 0, 10, 0x30, 0, 0, 0, 0, 0, 0, 0, 5, 0, 0, 0, 0, 'h', 'i'}, // GOAWAY
		{0, 0, 2, 0x70, 0, 0, 0, 1, 'x', 'y'},                          // unknown type
		{0, 0, 1, 0x10, 0x80, 0, 0, 3, 'z'},                            // DATA, reserved bit set
	}
	for _, fr := range frames {
		f.Add(fr)
	}
	f.Add(bytes.Join(frames, nil))
}

// Reading arbitrary bytes never panics, and every frame read, once its
// payload is drained through the reader it hands out, has consumed exactly
// its header and its declared length, so the next frame starts where it
// should.
func FuzzFramerReadFrame(f *testing.F) {
	fuzzSeeds(f)
	f.Fuzz(func(t *testing.T, b []byte) {
		cr := &countingReader{r: bytes.NewReader(b)}
		fr := NewFramer(cr, io.Discard)
		for {
			start := cr.n
			fm, err := fr.ReadFrame()
			if err != nil {
				return
			}
			_ = fm.(interface{ String() string }).String()
			switch fm := fm.(type) {
			case *Data:
				_, err = io.Copy(io.Discard, fm.Reader())
			case *GoAway:
				_, err = io.Copy(io.Discard, fm.Debug())
			case *Unknown:
				_, err = io.Copy(io.Discard, fm.PayloadReader())
			}
			if err != nil {
				return
			}
			if got, want := cr.n-start, int64(headerSize)+int64(fm.Length()); got != want {
				// a short read at the end of the input is not a framing error
				if cr.n == int64(len(b)) && got < want {
					return
				}
				t.Fatalf("%v frame consumed %d bytes, want %d", fm.Type(), got, want)
			}
		}
	})
}
