package muxado

import (
	"bytes"
	"io"
	"testing"
	"time"

	"golang.ngrok.com/muxado/v2/frame"
)

// fuzzTransport hands the session a fixed input, then EOF, and discards what
// the session writes.
type fuzzTransport struct {
	r *bytes.Reader
}

func (t *fuzzTransport) Read(p []byte) (int, error)  { return t.r.Read(p) }
func (t *fuzzTransport) Write(p []byte) (int, error) { return len(p), nil }
func (t *fuzzTransport) Close() error                { return nil }

// Whatever a remote sends, the session ends when the input does, and never
// with an internal error: bad input is the remote's protocol error, and an
// internal error means a bug here, such as a panic in the reader (which is
// recovered and reported as one). Both ends are fuzzed: client and server accept streams
// with different id parity.
func FuzzSessionReader(f *testing.F) {
	seeds := [][]byte{
		dataFrame(3, frame.FlagDataSyn, []byte("hello")),
		dataFrame(2, frame.FlagDataSyn|frame.FlagDataFin, nil),
		append(header(4, frame.TypeWndInc, 0, 3), 0, 0, 0x10, 0),
		append(header(4, frame.TypeRst, 0, 3), 0, 0, 0, byte(StreamCancelled)),
		goAwayFrame(3, uint32(NoError), []byte("bye")),
		append(header(3, 0x7, 0, 1), 'a', 'b', 'c'),
		dataFrame(0x80000003, frame.FlagDataSyn, []byte("r")),
		dataFrame(0x80000005, 0, []byte("u")),
	}
	for _, s := range seeds {
		f.Add(s, false)
		f.Add(s, true)
	}
	f.Add(bytes.Join(seeds, nil), false)
	f.Add(bytes.Join(seeds, nil), true)

	f.Fuzz(func(t *testing.T, in []byte, client bool) {
		trans := &fuzzTransport{r: bytes.NewReader(in)}
		var sess Session
		if client {
			sess = Client(trans, &Config{MaxWindowSize: 0x1000, AcceptBacklog: 4})
		} else {
			sess = Server(trans, &Config{MaxWindowSize: 0x1000, AcceptBacklog: 4})
		}
		// read whatever the streams carry, so that nothing waits on them
		go func() {
			for {
				str, err := sess.AcceptStream()
				if err != nil {
					return
				}
				go func() { _, _ = io.Copy(io.Discard, str) }()
			}
		}()

		done := make(chan struct{})
		var localErr error
		go func() {
			localErr, _, _ = sess.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("the session did not end after its input did")
		}
		if code, _ := GetError(localErr); code == InternalError {
			t.Fatalf("the session died with an internal error: %v", localErr)
		}
	})
}
