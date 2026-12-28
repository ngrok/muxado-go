package frame

import (
	"bytes"
	"strings"
	"testing"
)

// String describes an unknown frame type with a long payload without
// reading past the fixed-size body it holds.
func TestUnknownFrameString(t *testing.T) {
	t.Parallel()

	raw := append([]byte{0, 0, 32, 0x70, 0, 0, 0, 1}, make([]byte, 32)...)
	f, err := NewFramer(bytes.NewReader(raw), nil).ReadFrame()
	if err != nil {
		t.Fatal(err)
	}
	if s := f.(*Unknown).String(); !strings.Contains(s, "UNKNOWN") {
		t.Fatalf("String() = %q", s)
	}
}
