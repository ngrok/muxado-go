package frame

import (
	"bytes"
	"testing"
)

// The top bit of a stream id is reserved. A receiver ignores it, so that a
// peer that sets it can't make a frame miss its stream.
func TestReservedStreamIdBitIgnored(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{"DATA", []byte{0, 0, 1, 0x10, 0x80, 0, 0, 3, 'x'}},
		{"RST", []byte{0, 0, 4, 0x00, 0x80, 0, 0, 3, 0, 0, 0, 1}},
		{"WNDINC", []byte{0, 0, 4, 0x20, 0x80, 0, 0, 3, 0, 0, 0, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fr := NewFramer(bytes.NewReader(tc.raw), nil)
			f, err := fr.ReadFrame()
			if err != nil {
				t.Fatal(err)
			}
			if f.StreamId() != 3 {
				t.Fatalf("stream id = 0x%x, want 3", f.StreamId())
			}
		})
	}

	t.Run("GOAWAY last stream id", func(t *testing.T) {
		raw := []byte{0, 0, 8, 0x30, 0, 0, 0, 0, 0x80, 0, 0, 7, 0, 0, 0, 0}
		f, err := NewFramer(bytes.NewReader(raw), nil).ReadFrame()
		if err != nil {
			t.Fatal(err)
		}
		if id := f.(*GoAway).LastStreamId(); id != 7 {
			t.Fatalf("last stream id = 0x%x, want 7", id)
		}
	})
}
