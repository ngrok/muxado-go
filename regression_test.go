package muxado

import (
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.ngrok.com/muxado/v2/frame"
)

// rawFrame is what a rawPeer saw of a frame sent by the session under test.
type rawFrame struct {
	ftype     frame.Type
	streamId  frame.StreamId
	flags     frame.Flags
	errorCode frame.ErrorCode // RST and GOAWAY
	lastId    frame.StreamId  // GOAWAY
	payload   []byte          // DATA and GOAWAY debug
}

// rawPeer drives a session from the other end of the transport one frame at
// a time, so a test can send frames a well-behaved muxado never would.
type rawPeer struct {
	t      *testing.T
	conn   *fakeConn
	fr     frame.Framer
	frames chan rawFrame
	writes chan []byte
}

func newRawPeer(t *testing.T, conn *fakeConn) *rawPeer {
	t.Helper()
	p := &rawPeer{
		t:      t,
		conn:   conn,
		fr:     frame.NewFramer(conn, conn),
		frames: make(chan rawFrame, 64),
		writes: make(chan []byte, 64),
	}
	// Everything the session writes is read in the background, so that the
	// session never blocks on the synchronous pipe.
	go func() {
		defer close(p.frames)
		for {
			f, err := p.fr.ReadFrame()
			if err != nil {
				return
			}
			rf := rawFrame{ftype: f.Type(), streamId: f.StreamId(), flags: f.Flags()}
			switch f := f.(type) {
			case *frame.Rst:
				rf.errorCode = f.ErrorCode()
			case *frame.GoAway:
				rf.errorCode = f.ErrorCode()
				rf.lastId = f.LastStreamId()
				rf.payload, err = io.ReadAll(f.Debug())
			case *frame.Data:
				rf.payload, err = io.ReadAll(f.Reader())
			case *frame.Unknown:
				_, err = io.Copy(io.Discard, f.PayloadReader())
			}
			if err != nil {
				return
			}
			p.frames <- rf
		}
	}()
	// Writes are serialized through one goroutine, in order, for the same
	// reason.
	go func() {
		for b := range p.writes {
			if _, err := conn.Write(b); err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() { close(p.writes); _ = conn.Close() })
	return p
}

// write sends raw bytes to the session.
func (p *rawPeer) write(b []byte) { p.writes <- b }

// header encodes a frame header.
func header(length int, ftype frame.Type, flags frame.Flags, id uint32) []byte {
	return []byte{
		byte(length >> 16), byte(length >> 8), byte(length),
		byte(ftype)<<4 | byte(flags),
		byte(id >> 24), byte(id >> 16), byte(id >> 8), byte(id),
	}
}

func dataFrame(id uint32, flags frame.Flags, payload []byte) []byte {
	return append(header(len(payload), frame.TypeData, flags, id), payload...)
}

func goAwayFrame(lastId uint32, code uint32, debug []byte) []byte {
	b := header(8+len(debug), frame.TypeGoAway, 0, 0)
	b = append(b,
		byte(lastId>>24), byte(lastId>>16), byte(lastId>>8), byte(lastId),
		byte(code>>24), byte(code>>16), byte(code>>8), byte(code))
	return append(b, debug...)
}

// next returns the next frame the session sent, failing the test if none
// arrives in time.
func (p *rawPeer) next() rawFrame {
	p.t.Helper()
	select {
	case f, ok := <-p.frames:
		if !ok {
			p.t.Fatal("the session closed the transport")
		}
		return f
	case <-time.After(5 * time.Second):
		p.t.Fatal("timed out waiting for a frame from the session")
	}
	return rawFrame{}
}

// nextRst skips frames until an RST and returns it.
func (p *rawPeer) nextRst() rawFrame {
	p.t.Helper()
	for {
		if f := p.next(); f.ftype == frame.TypeRst {
			return f
		}
	}
}

// A stream opened before the remote's GOAWAY sends its SYN with its first
// write, which can arrive after the GOAWAY was sent. The SYN is refused, and
// its payload must still be read off the transport: otherwise the session
// parses the payload as the next frame header.
func TestRefusedSynAfterGoAwayKeepsFraming(t *testing.T) {
	t.Parallel()

	local, remote := newFakeConnPair()
	sess := Server(local, nil)
	defer func() { _ = sess.Close() }()
	peer := newRawPeer(t, remote)

	go func() { _ = sess.(*session).GoAway(NoError, nil, time.Time{}) }()
	if f := peer.next(); f.ftype != frame.TypeGoAway {
		t.Fatalf("got %v, want the session's GOAWAY", f.ftype)
	}

	// The payload, read as a header, is a DATA frame for stream 0x41414141.
	peer.write(dataFrame(3, frame.FlagDataSyn, []byte("\x00\x00\x08\x10AAAAzzzzzzzz")))
	// A DATA frame for a stream that never existed is answered with an RST.
	peer.write(dataFrame(5, 0, []byte("x")))

	if f := peer.nextRst(); f.streamId != 3 || f.errorCode != frame.ErrorCode(StreamRefused) {
		t.Fatalf("got RST for 0x%x code %d, want stream 3 refused", f.streamId, f.errorCode)
	}
	if f := peer.nextRst(); f.streamId != 5 || f.errorCode != frame.ErrorCode(StreamClosed) {
		t.Fatalf("got RST for 0x%x code %d, want stream 5 closed: the refused SYN's payload was parsed as a frame", f.streamId, f.errorCode)
	}
}

// A GOAWAY's debug data is kept up to 1 MB. Anything past that still has to
// be read off the transport to get to the next frame.
func TestLongGoAwayDebugKeepsFraming(t *testing.T) {
	t.Parallel()

	local, remote := newFakeConnPair()
	sess := Server(local, nil)
	defer func() { _ = sess.Close() }()
	peer := newRawPeer(t, remote)

	// The 16 bytes past the limit, read as a header, are an RST with the
	// wrong length, which kills the session.
	debug := make([]byte, 0x100000+16)
	for i := range 0x100000 {
		debug[i] = 'd'
	}
	peer.write(goAwayFrame(0, uint32(NoError), debug))
	// A DATA frame for a stream that never existed is answered with an RST.
	peer.write(dataFrame(5, 0, []byte("x")))

	if f := peer.nextRst(); f.streamId != 5 || f.errorCode != frame.ErrorCode(StreamClosed) {
		t.Fatalf("got RST for 0x%x code %d, want stream 5 closed", f.streamId, f.errorCode)
	}
	if got := len(sess.(*session).remoteDebug.Load().(remoteDebug).lastBytes); got != 0x100000 {
		t.Fatalf("kept %d bytes of debug data, want %d", got, 0x100000)
	}
}

// Streams send their SYN with their first write, so the remote's stream 5
// can arrive before its stream 3. The GOAWAY that follows must still name 5
// as the last stream handled, or the remote closes stream 5 as refused.
func TestGoAwayLastIdIsHighestSeen(t *testing.T) {
	t.Parallel()

	local, remote := newFakeConnPair()
	sess := Server(local, nil)
	defer func() { _ = sess.Close() }()
	peer := newRawPeer(t, remote)

	peer.write(dataFrame(5, frame.FlagDataSyn, nil))
	peer.write(dataFrame(3, frame.FlagDataSyn, nil))
	for range 2 {
		if _, err := sess.AcceptStream(); err != nil {
			t.Fatal(err)
		}
	}

	go func() { _ = sess.(*session).GoAway(NoError, nil, time.Time{}) }()
	f := peer.next()
	if f.ftype != frame.TypeGoAway {
		t.Fatalf("got %v, want GOAWAY", f.ftype)
	}
	if f.lastId != 5 {
		t.Fatalf("GOAWAY last stream id = %d, want 5", f.lastId)
	}
}

// A DATA frame whose stream id has the reserved top bit set is for the
// stream without it. Before the bit was ignored, the frame missed the stream
// map, and packing the RST for the 32-bit id failed and killed the session.
func TestReservedStreamIdBit(t *testing.T) {
	t.Parallel()

	local, remote := newFakeConnPair()
	sess := Server(local, nil)
	defer func() { _ = sess.Close() }()
	peer := newRawPeer(t, remote)

	peer.write(dataFrame(3, frame.FlagDataSyn, []byte("a")))
	str, err := sess.AcceptStream()
	if err != nil {
		t.Fatal(err)
	}
	peer.write(dataFrame(0x80000003, 0, []byte("b")))
	peer.write(dataFrame(0x80000005, 0, []byte("c")))

	buf := make([]byte, 2)
	if _, err := io.ReadFull(str, buf); err != nil || string(buf) != "ab" {
		t.Fatalf("read %q, %v; want \"ab\"", buf, err)
	}
	if f := peer.nextRst(); f.streamId != 5 || f.errorCode != frame.ErrorCode(StreamClosed) {
		t.Fatalf("got RST for 0x%x code %d, want stream 5 closed", f.streamId, f.errorCode)
	}
}

// A Write that times out after the session's writer has taken its frame
// leaves that frame with the writer, which writes it out later. The next
// Write must not pack its frame into the same frame struct: that changed the
// header of a frame on its way to the transport, a data race that sent the
// first frame without its SYN and with the second Write's payload. (Both
// Writes report an error although their bytes still go out; a later change
// to the write path counts them.)
func TestTimedOutWriteLeavesFrameToWriter(t *testing.T) {
	t.Parallel()

	local, remote := newFakeConnPair()
	sess := Client(local, nil)
	defer func() { _ = sess.Close() }()

	str, err := sess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}

	// Nothing reads the transport yet, so the writer blocks writing the
	// first frame, and both Writes time out.
	for _, b := range []string{"a", "b"} {
		_ = str.SetWriteDeadline(time.Now().Add(20 * time.Millisecond))
		if _, err := str.Write([]byte(b)); err == nil {
			t.Fatalf("Write(%q) did not time out", b)
		}
	}

	peer := newRawPeer(t, remote)
	f := peer.next()
	if !f.flags.IsSet(frame.FlagDataSyn) || string(f.payload) != "a" {
		t.Fatalf("first frame has SYN %v and payload %q, want SYN and \"a\"", f.flags.IsSet(frame.FlagDataSyn), f.payload)
	}
	if f := peer.next(); f.flags.IsSet(frame.FlagDataSyn) || string(f.payload) != "b" {
		t.Fatalf("second frame has SYN %v and payload %q, want no SYN and \"b\"", f.flags.IsSet(frame.FlagDataSyn), f.payload)
	}
}

// slowCloser is a transport whose Close takes until release is closed.
type slowCloser struct {
	io.ReadWriteCloser
	release chan struct{}
	closed  atomic.Bool
}

func (c *slowCloser) Close() error {
	<-c.release
	c.closed.Store(true)
	return c.ReadWriteCloser.Close()
}

// When Wait returns, the session has closed its transport, so a caller can
// reuse or account for the connection straight away. Closing the transport
// is made slow, so that Wait returning first is caught every time.
func TestTransportClosedWhenWaitReturns(t *testing.T) {
	t.Parallel()

	local, remote := newFakeConnPair()
	remote.Discard()
	defer func() { _ = remote.Close() }()
	trans := &slowCloser{ReadWriteCloser: local, release: make(chan struct{})}
	sess := Client(trans, nil)
	go func() { _ = sess.Close() }()
	time.AfterFunc(50*time.Millisecond, func() { close(trans.release) })

	_, _, _ = sess.Wait()
	if !trans.closed.Load() {
		t.Fatal("Wait returned before the session closed its transport")
	}
}

// A Write of no bytes sends nothing, so it must leave the SYN for the first
// frame that is sent. It used to spend it: the next Write went out without
// SYN, and the remote answered the unknown stream with an RST.
func TestEmptyFirstWriteKeepsSyn(t *testing.T) {
	t.Parallel()

	local, remote := newFakeConnPair()
	sess := Client(local, nil)
	defer func() { _ = sess.Close() }()
	peer := newRawPeer(t, remote)

	str, err := sess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	if n, err := str.Write(nil); n != 0 || err != nil {
		t.Fatalf("Write(nil) = %d, %v", n, err)
	}
	if _, err := str.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if f := peer.next(); f.ftype != frame.TypeData || !f.flags.IsSet(frame.FlagDataSyn) {
		t.Fatalf("first frame is %v with flags %d, want DATA with SYN", f.ftype, f.flags)
	}
}

// When several goroutines make a new stream's first Write at once, the frame
// that goes out first carries the SYN, whichever Write it belongs to.
func TestConcurrentFirstWritesSendSynFirst(t *testing.T) {
	t.Parallel()

	for range 50 {
		local, remote := newFakeConnPair()
		sess := Client(local, nil)
		peer := newRawPeer(t, remote)

		str, err := sess.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		const writers = 4
		errc := make(chan error, writers)
		for range writers {
			go func() {
				_, err := str.Write([]byte("x"))
				errc <- err
			}()
		}
		for range writers {
			if err := <-errc; err != nil {
				t.Fatal(err)
			}
		}
		for i := range writers {
			f := peer.next()
			if syn := f.flags.IsSet(frame.FlagDataSyn); syn != (i == 0) {
				t.Fatalf("frame %d has SYN %v", i, syn)
			}
		}
		_ = sess.Close()
	}
}

// A write that races a local Close gets a muxado error, never the transport's
// own error about the connection the session has just closed.
func TestWriteDuringCloseGetsSessionError(t *testing.T) {
	t.Parallel()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			srv := Server(c, nil)
			go func() {
				for {
					str, err := srv.Accept()
					if err != nil {
						return
					}
					go func() { _, _ = io.Copy(io.Discard, str) }()
				}
			}()
		}
	}()

	buf := make([]byte, 1024)
	for round := range 100 {
		c, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		sess := Client(c, nil)
		var wg sync.WaitGroup
		errs := make(chan error, 4)
		for range 4 {
			wg.Go(func() {
				str, err := sess.OpenStream()
				if err != nil {
					errs <- err
					return
				}
				for {
					if _, err := str.Write(buf); err != nil {
						errs <- err
						return
					}
				}
			})
		}
		time.Sleep(2 * time.Millisecond)
		_ = sess.Close()
		wg.Wait()
		close(errs)
		for err := range errs {
			if code, _ := GetError(err); code != SessionClosed && code != RemoteGoneAway {
				t.Fatalf("round %d: write during Close returned %q, not SessionClosed or RemoteGoneAway", round, err)
			}
		}
	}
}

// failingConn fails every Write with err, and blocks Read until Close.
type failingConn struct {
	err    error
	closed chan struct{}
	once   sync.Once
}

func (c *failingConn) Read([]byte) (int, error)  { <-c.closed; return 0, io.EOF }
func (c *failingConn) Write([]byte) (int, error) { return 0, c.err }
func (c *failingConn) Close() error              { c.once.Do(func() { close(c.closed) }); return nil }

// A write that fails before anything closed the session still reports its
// own error, and the session dies with it: only a failure the session caused
// by closing its transport is reported as SessionClosed.
func TestWriteFailureBeforeCloseIsReported(t *testing.T) {
	t.Parallel()

	errReset := errors.New("connection reset by peer")
	sess := Client(&failingConn{err: errReset, closed: make(chan struct{})}, nil)
	str, err := sess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := str.Write([]byte("hello")); !errors.Is(err, errReset) {
		t.Fatalf("Write returned %v, want the transport's error", err)
	}
	if err, _, _ := sess.Wait(); !errors.Is(err, errReset) {
		t.Fatalf("Wait returned %v, want the transport's error", err)
	}
}
