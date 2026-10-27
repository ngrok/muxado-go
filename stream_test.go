package muxado

import (
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"golang.ngrok.com/muxado/v2/frame"
)

func TestCloseWrite(t *testing.T) {
	t.Parallel()

	local, remote := newFakeConnPair()

	s := Client(local, &Config{NewFramer: debugFramer("CLIENT")})

	done := make(chan int)
	go func() {
		fr := debugFramer("SERVER")(remote, remote)
		readFrame := func(ftype frame.Type) frame.Frame {
			f, err := fr.ReadFrame()
			if err != nil {
				t.Errorf("Failed to read next frame: %v", err)
				return nil
			}
			if f.Type() != ftype {
				t.Errorf("Wrong frame type. Got %v, expected %v", f.Type(), ftype)
				return nil
			}
			return f
		}

		f := readFrame(frame.TypeData)
		if f.Length() != 10 {
			t.Errorf("Wrong data length. Got %d, expected %d", f.Length(), 10)
			return
		}
		n, _ := io.Copy(io.Discard, f.(*frame.Data).Reader())
		if n != 10 {
			t.Errorf("Wrong read size. Got %d, expected %d", n, 10)
			return
		}

		f = readFrame(frame.TypeData)
		if f.Length() != 0 {
			t.Errorf("Wrong data length. Got %d, expected %d", f.Length(), 0)
			return
		}
		if !f.(*frame.Data).Fin() {
			t.Errorf("Expected fin flag on final data frame.")
			return
		}

		// io.Pipe is weird and apparently sometimes doesn't acknowledge a write completion
		// until the next read
		_, _ = remote.Read([]byte{})

		close(done)
	}()

	str, err := s.OpenStream()
	if err != nil {
		t.Fatalf("Failed to open stream: %v", err)
	}

	_, err = str.Write(make([]byte, 10))
	if err != nil {
		t.Fatalf("Failed to write data: %v", err)
	}

	err = str.CloseWrite()
	if err != nil {
		t.Fatalf("Failed to close write")
	}

	<-done
}

// The tests below are muxado v1's stream tests, which were left commented out
// when the package moved to the v2 API. Each drives a session from a raw
// framer on the other end of the transport.

// A DATA frame for a stream the remote has already reset is answered with
// an RST STREAM_CLOSED, like DATA for a stream that never existed, and the
// session lives on.
func TestDataAfterRst(t *testing.T) {
	t.Parallel()

	local, remote := newFakeConnPair()
	sess := Server(local, nil)
	defer func() { _ = sess.Close() }()
	peer := newRawPeer(t, remote)

	peer.write(dataFrame(301, frame.FlagDataSyn, nil))
	peer.write(append(header(4, frame.TypeRst, 0, 301), 0, 0, 0, byte(StreamCancelled)))
	peer.write(dataFrame(301, 0, []byte{0xa, 0xff}))

	if f := peer.nextRst(); f.streamId != 301 || f.errorCode != frame.ErrorCode(StreamClosed) {
		t.Fatalf("got RST for %d code %d, want stream 301 closed", f.streamId, f.errorCode)
	}

	// the session still works
	peer.write(dataFrame(303, frame.FlagDataSyn, nil))
	for {
		str, err := sess.AcceptStream()
		if err != nil {
			t.Fatal(err)
		}
		if str.Id() == 303 {
			break
		}
	}
}

// A remote that sends more than the window allows gets an RST
// FLOW_CONTROL_ERROR for that stream.
func TestFlowControlError(t *testing.T) {
	t.Parallel()

	local, remote := newFakeConnPair()
	sess := Server(local, &Config{MaxWindowSize: 10})
	defer func() { _ = sess.Close() }()
	peer := newRawPeer(t, remote)

	peer.write(dataFrame(301, frame.FlagDataSyn, nil))
	peer.write(dataFrame(301, 0, make([]byte, 11)))

	if f := peer.nextRst(); f.streamId != 301 || f.errorCode != frame.ErrorCode(FlowControlError) {
		t.Fatalf("got RST for %d code %d, want stream 301 flow control error", f.streamId, f.errorCode)
	}
}

// After a stream is reset locally, DATA the remote sent before it saw the
// RST is dropped quietly: the session doesn't answer it with a second RST.
func TestTolerateLateFrameAfterRst(t *testing.T) {
	t.Parallel()

	local, remote := newFakeConnPair()
	sess := Client(local, nil)
	defer func() { _ = sess.Close() }()
	peer := newRawPeer(t, remote)

	str, err := sess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := str.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if f := peer.next(); f.ftype != frame.TypeData || !f.flags.IsSet(frame.FlagDataSyn) {
		t.Fatalf("got %v flags %d, want the stream's SYN", f.ftype, f.flags)
	}
	str.(*stream).resetWith(StreamCancelled, errors.New("cancel"))
	if f := peer.next(); f.ftype != frame.TypeRst || f.streamId != frame.StreamId(str.Id()) {
		t.Fatalf("got %v for %d, want the stream's RST", f.ftype, f.streamId)
	}

	peer.write(dataFrame(str.Id(), 0, []byte{1, 2, 3}))

	select {
	case f, ok := <-peer.frames:
		if ok {
			t.Fatalf("the session answered a late DATA frame with %v", f.ftype)
		}
		t.Fatal("the session closed the transport")
	case <-time.After(200 * time.Millisecond):
	}
}

// A stream is removed from the session once both sides have half-closed it.
func TestRemoveAfterHalfClose(t *testing.T) {
	t.Parallel()

	local, remote := newFakeConnPair()
	sess := Client(local, nil)
	defer func() { _ = sess.Close() }()
	peer := newRawPeer(t, remote)

	str, err := sess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	peer.write(dataFrame(str.Id(), frame.FlagDataFin, []byte{1, 2, 3}))
	if _, err := io.ReadAll(str); err != nil {
		t.Fatal(err)
	}
	if err := str.CloseWrite(); err != nil {
		t.Fatal(err)
	}

	// the reader records the remote's FIN just after Read sees EOF
	waitFor(t, "the stream to be removed after both sides half-closed it", func() bool {
		_, ok := sess.(*session).streams.Get(frame.StreamId(str.Id()))
		return !ok
	})
}

// DATA after the remote's FIN on the same stream is answered with an RST
// STREAM_CLOSED.
func TestDataAfterFin(t *testing.T) {
	t.Parallel()

	local, remote := newFakeConnPair()
	sess := Server(local, nil)
	defer func() { _ = sess.Close() }()
	peer := newRawPeer(t, remote)

	peer.write(dataFrame(301, frame.FlagDataSyn|frame.FlagDataFin, []byte{1}))
	peer.write(dataFrame(301, 0, []byte{2}))

	if f := peer.nextRst(); f.streamId != 301 || f.errorCode != frame.ErrorCode(StreamClosed) {
		t.Fatalf("got RST for %d code %d, want stream 301 closed", f.streamId, f.errorCode)
	}
}

// A stream whose first frame carries SYN|FIN (the opener has nothing to send)
// is only half-closed: the accepting side must still be able to write its
// response.
func TestAcceptorCanWriteAfterSynFin(t *testing.T) {
	t.Parallel()

	c, s := net.Pipe()
	client, server := Client(c, nil), Server(s, nil)
	defer func() { _ = client.Close() }()
	defer func() { _ = server.Close() }()

	str, err := client.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	// nothing has been written yet, so this sends one DATA frame with SYN|FIN
	if err := str.CloseWrite(); err != nil {
		t.Fatal(err)
	}

	errc := make(chan error, 1)
	go func() {
		sstr, err := server.AcceptStream()
		if err != nil {
			errc <- err
			return
		}
		_, err = sstr.Write([]byte("response"))
		_ = sstr.Close()
		errc <- err
	}()

	_ = str.SetReadDeadline(time.Now().Add(5 * time.Second))
	got, err := io.ReadAll(str)
	if err := <-errc; err != nil {
		t.Fatalf("acceptor Write on a stream opened with SYN|FIN: %v", err)
	}
	if err != nil || string(got) != "response" {
		t.Fatalf("opener read %q, %v; want %q", got, err, "response")
	}
}

func TestWriteDeadlineWhileWindowFull(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		deadline func() time.Time
	}{
		{name: "expired before the write", deadline: time.Now},
		{name: "expires while the write waits", deadline: func() time.Time { return time.Now().Add(50 * time.Millisecond) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			local, remote := newFakeConnPair()
			go func() { _, _ = io.Copy(io.Discard, remote) }()
			s := Client(local, &Config{MaxWindowSize: 10})
			defer func() { _ = s.Close() }()

			str, err := s.OpenStream()
			if err != nil {
				t.Fatalf("Failed to open stream: %v", err)
			}
			if _, err := str.Write(make([]byte, 10)); err != nil {
				t.Fatalf("Failed to fill the window: %v", err)
			}
			if err := str.SetWriteDeadline(tc.deadline()); err != nil {
				t.Fatalf("Failed to set the write deadline: %v", err)
			}

			_, err = str.Write([]byte{0})
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("Write returned %v, expected %v", err, os.ErrDeadlineExceeded)
			}
			if code, _ := GetError(err); code != WriteTimeout {
				t.Fatalf("Write returned %v, expected a WriteTimeout error code", err)
			}
			var netErr net.Error
			if !errors.As(err, &netErr) || !netErr.Timeout() {
				t.Fatalf("Write returned %v, expected a net.Error that is a timeout", err)
			}
		})
	}
}

// Close does not cut off a Write that is waiting for window: it waits for
// the Write, as it always has, and every byte reaches the remote before the
// FIN. Cutting the Write off and sending a FIN would hand the remote a
// truncated stream that looks complete. A write deadline is how a caller
// gives up on such a Write (see TestSetWriteDeadlineDuringBlockedWrite).
func TestCloseWaitsForBlockedWrite(t *testing.T) {
	t.Parallel()

	c, s := net.Pipe()
	client, server := Client(c, nil), Server(s, nil)
	defer func() { _ = client.Close() }()
	defer func() { _ = server.Close() }()
	accepted := make(chan Stream, 1)
	go func() {
		str, err := server.AcceptStream()
		if err == nil {
			accepted <- str
		}
	}()

	str, err := client.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	const size = 1 << 20 // four windows: the Write waits for the remote to read
	wrote := make(chan error, 1)
	go func() {
		_, err := str.Write(make([]byte, size))
		wrote <- err
	}()
	time.Sleep(100 * time.Millisecond)

	closed := make(chan struct{})
	go func() { _ = str.Close(); close(closed) }()
	select {
	case <-closed:
		t.Fatal("Close returned while a Write was still waiting for window")
	case <-time.After(100 * time.Millisecond):
	}

	remote := <-accepted
	n, err := io.Copy(io.Discard, remote)
	if n != size || err != nil {
		t.Fatalf("remote read %d bytes, %v; want %d, nil", n, err, size)
	}
	if err := <-wrote; err != nil {
		t.Fatalf("Write = %v", err)
	}
	<-closed
}

// SetWriteDeadline does not wait for a Write in progress, and the new
// deadline applies to a Write that is already waiting for window.
func TestSetWriteDeadlineDuringBlockedWrite(t *testing.T) {
	t.Parallel()

	local, remote := newFakeConnPair()
	go func() { _, _ = io.Copy(io.Discard, remote) }()
	s := Client(local, &Config{MaxWindowSize: 10})
	defer func() { _ = s.Close() }()

	str, err := s.OpenStream()
	if err != nil {
		t.Fatalf("Failed to open stream: %v", err)
	}
	wrote := make(chan error, 1)
	go func() {
		_, err := str.Write(make([]byte, 11)) // one more byte than the window
		wrote <- err
	}()
	time.Sleep(50 * time.Millisecond)

	set := make(chan struct{})
	go func() {
		_ = str.SetWriteDeadline(time.Now().Add(50 * time.Millisecond))
		close(set)
	}()
	select {
	case <-set:
	case <-time.After(2 * time.Second):
		t.Fatal("SetWriteDeadline blocked behind a Write that is waiting for window")
	}
	select {
	case err := <-wrote:
		if code, _ := GetError(err); code != WriteTimeout {
			t.Fatalf("Write returned %v, want a write timeout", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Write still blocked after its deadline passed")
	}
}
