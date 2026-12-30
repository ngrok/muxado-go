package muxado

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"golang.ngrok.com/muxado/v2/frame"
)

const (
	transportWriteBufSize = 64 * 1024
)

var writeBufPool = sync.Pool{
	New: func() any {
		return bufio.NewWriterSize(nil, transportWriteBufSize)
	},
}

// swappableWriter forwards Write calls to the *bufio.Writer borrowed from
// writeBufPool for the duration of a single write batch. Only accessed by the
// session's writer goroutine.
type swappableWriter struct {
	w *bufio.Writer
}

func (sw *swappableWriter) Write(p []byte) (int, error) {
	return sw.w.Write(p)
}

// private interface for Sessions to call Streams
type streamPrivate interface {
	Stream
	handleStreamData(*frame.Data) error
	handleStreamRst(*frame.Rst) error
	handleStreamWndInc(*frame.WndInc) error
	closeWith(error)
}

// factory function that creates new streams
type streamFactory func(sess sessionPrivate, id frame.StreamId, windowSize uint32, fin bool, init bool) streamPrivate

// checks the parity of a stream id (local vs remote, client vs server)
type parityFn func(frame.StreamId) bool

// state for each half of the session (remote and local)
type halfState struct {
	goneAway atomic.Uint32 // true if that half of the stream has gone away
	lastId   atomic.Uint32 // last id used/seen from one half of the session
}

// session implements a simple streaming session manager. It has the following characteristics:
//
// - When closing the Session, it does not linger, all pending write operations will fail immediately.
// - It offers no customization of settings like window size/ping time
type session struct {
	dieOnce atomic.Bool // guarantees only one die() call proceeds
	local   halfState   // client state
	remote  halfState   // server state

	config      *Config            // session configuration
	transport   io.ReadWriteCloser // multiplexing over this transport stream
	writeTarget swappableWriter    // delegates framer writes to a pooled bufio.Writer during each batch
	framer      frame.Framer       // framer
	streams     *streamMap         // all active streams
	accept      *acceptQueue       // new streams opened by the remote
	isLocal     parityFn           // determines if a stream id is local or remote
	writeFrames chan writeReq      // write requests for the framer

	dead   chan struct{} // closed when dead
	dieErr error         // the first error that caused session termination

	// debug information received from the remote end via GOAWAY frame
	remoteDebug atomic.Value

	// intrusive singly-linked queue of streams with pending WNDINC credit
	wndIncMu   sync.Mutex
	wndIncHead *stream
	wndIncTail *stream
	wndIncWake chan struct{}
}

type remoteDebug struct {
	err       error
	lastBytes []byte
}

// Client returns a new muxado client-side connection using trans as the transport.
func Client(trans io.ReadWriteCloser, config *Config) Session {
	return newSession(trans, config, true)
}

// Server returns a muxado server session using trans as the transport.
func Server(trans io.ReadWriteCloser, config *Config) Session {
	return newSession(trans, config, false)
}

func newSession(transport io.ReadWriteCloser, config *Config, isClient bool) Session {
	if config == nil {
		config = &zeroConfig
	}
	config.initDefaults()
	sess := &session{
		transport:   transport,
		streams:     newStreamMap(),
		accept:      newAcceptQueue(int(config.AcceptBacklog)),
		writeFrames: make(chan writeReq, config.writeFrameQueueDepth),
		dead:        make(chan struct{}),
		config:      config,
		wndIncWake:  make(chan struct{}, 1),
	}
	sess.framer = config.NewFramer(transport, &sess.writeTarget)
	sess.remoteDebug.Store(remoteDebug{})
	if isClient {
		sess.isLocal = sess.isClient
		sess.local.lastId.Add(1)
	} else {
		sess.isLocal = sess.isServer
		sess.remote.lastId.Add(1)
	}
	go sess.reader()
	go sess.writer()
	return sess
}

// check if a stream id is for a client stream. client streams are odd
func (s *session) isClient(id frame.StreamId) bool {
	return uint32(id)&1 == 1
}

func (s *session) isServer(id frame.StreamId) bool {
	return !s.isClient(id)
}

// //////////////////////////////
// public interface
// //////////////////////////////
func (s *session) Open() (net.Conn, error) {
	return s.OpenStream()
}

func (s *session) OpenStream() (Stream, error) {
	// check if the remote has gone away
	if s.remote.goneAway.Load() == 1 {
		return nil, remoteGoneAway
	}

	// get the next id we can use
	nextId := frame.StreamId(s.local.lastId.Add(2))
	if nextId&(1<<31) > 0 {
		return nil, streamsExhausted
	}

	// make the stream and add it to the stream map
	str := s.config.newStream(s, nextId, s.config.MaxWindowSize, false, true)
	if !s.streams.Set(nextId, str) {
		// race with die, abandon this stream
		str.closeWith(sessionClosed)
		return nil, remoteGoneAway
	}

	return str, nil
}

func (s *session) AcceptStream() (Stream, error) {
	for {
		if str, ok := s.accept.pop(); ok {
			return str, nil
		}
		select {
		case <-s.accept.ready:
			continue
		case <-s.dead:
		}
		// a stream can be queued between the pop above and the session dying
		if str, ok := s.accept.pop(); ok {
			return str, nil
		}
		break
	}

	if s.dieErr == nil {
		return nil, &muxadoError{NoError, nil}
	} else {
		return nil, s.dieErr
	}
}

func (s *session) Accept() (net.Conn, error) {
	return s.AcceptStream()
}

func (s *session) Close() error {
	return s.die(sessionClosed)
}

func (s *session) GoAway(errCode ErrorCode, debug []byte, dl time.Time) (err error) {
	// mark that we've told the client to go away
	s.local.goneAway.Store(1)
	f := new(frame.GoAway)
	remoteId := frame.StreamId(s.remote.lastId.Load())
	if err := f.Pack(remoteId, frame.ErrorCode(errCode), debug); err != nil {
		return fromFrameError(err)
	}
	return s.writeFrame(f, dl)
}

type addr struct {
	locality string
}

func (a *addr) Network() string {
	return "muxado"
}

func (a *addr) String() string {
	return "muxado: " + a.locality
}

func (s *session) LocalAddr() net.Addr {
	type localAddr interface {
		LocalAddr() net.Addr
	}
	if a, ok := s.transport.(localAddr); ok {
		return a.LocalAddr()
	} else {
		return &addr{"local"}
	}
}

func (s *session) RemoteAddr() net.Addr {
	type remoteAddr interface {
		RemoteAddr() net.Addr
	}
	if a, ok := s.transport.(remoteAddr); ok {
		return a.RemoteAddr()
	} else {
		return &addr{"remote"}
	}
}

func (s *session) Addr() net.Addr {
	return s.LocalAddr()
}

// nolint:staticcheck // For backwards compatibility, don't fix the 'error
// last' lint until we're ready for a major version bump.
func (s *session) Wait() (error, error, []byte) {
	<-s.dead
	dbg := s.remoteDebug.Load().(remoteDebug)
	return s.dieErr, dbg.err, dbg.lastBytes
}

////////////////////////////////
// private interface for streams
////////////////////////////////

// removeStream removes a stream from this session's stream registry
//
// It does not error if the stream is not present
func (s *session) removeStream(id frame.StreamId) {
	s.streams.Delete(id)
}

type writeReq struct {
	f   frame.Frame
	err chan error
}

var pool = make(chan chan error, 1024)

func poolGet() any {
	select {
	case item := <-pool:
		return item
	default:
		return make(chan error, 1)
	}
}

func poolPut(x any) {
	select {
	case pool <- x.(chan error):
	default:
	}
}

// timerPool holds stopped timers for writeFrame, so that a stream with a
// write deadline does not allocate a timer and its channel for every frame.
var timerPool sync.Pool

func getTimer(d time.Duration) *time.Timer {
	if t, ok := timerPool.Get().(*time.Timer); ok {
		t.Reset(d)
		return t
	}
	return time.NewTimer(d)
}

func putTimer(t *time.Timer) {
	if !t.Stop() {
		// The timer has fired. Don't reuse it: under Go 1.23 to 1.26 with
		// GODEBUG=asynctimerchan=1 (the default there for a main module
		// that declares an older Go version) its value may still be on its
		// way to the channel, and the next user would find it and time out
		// at once. Fired timers are the rare case, so dropping them costs
		// little.
		return
	}
	timerPool.Put(t)
}

// writeFrame writes the given frame to the framer and returns the error from the write operation
func (s *session) writeFrame(f frame.Frame, dl time.Time) error {
	var timeout <-chan time.Time
	if !dl.IsZero() {
		t := getTimer(time.Until(dl))
		defer putTimer(t)
		timeout = t.C
	}
	req := writeReq{f: f, err: poolGet().(chan error)}
	select {
	case s.writeFrames <- req:
	case <-s.dead:
		return sessionClosed
	case <-timeout:
		return writeTimeout
	}
	select {
	case err := <-req.err:
		poolPut(req.err)
		return err
	case <-timeout:
		return writeTimeout
	case <-s.dead:
		return sessionClosed
	}
}

// like writeFrame but it returns immediately, do not use with any frame/buffer that will be reused
// or free'd
func (s *session) writeFrameAsync(f frame.Frame) error {
	req := writeReq{f: f}
	select {
	case s.writeFrames <- req:
		return nil
	case <-s.dead:
		return sessionClosed
	}
}

// die closes the session cleanly with the given error and protocol error code
func (s *session) die(err error) error {
	// only one shutdown ever happens
	if s.dieOnce.Swap(true) {
		return sessionClosed
	}

	// try to send a GOAWAY frame
	errorCode, _ := GetError(err)
	debug := []byte(err.Error())
	if err == sessionClosed {
		errorCode = NoError
		debug = []byte("no error")
	}
	_ = s.GoAway(errorCode, debug, time.Now().Add(250*time.Millisecond))

	// close the transport before signaling dead so Wait() callers observe a closed transport
	_ = s.transport.Close()

	// yay, we're dead
	s.dieErr = err
	close(s.dead)

	// notify all of the streams that we're closing
	for _, str := range s.streams.Drain() {
		str.closeWith(sessionClosed)
	}

	return nil
}

////////////////////////////////
// internal methods
////////////////////////////////

// queueWndInc appends a stream to the writer's pending WNDINC list and wakes
// the writer goroutine. Callers must only invoke this on a 0 -> >0 transition
// of st.recvConsumed so each stream appears in the list at most once.
func (s *session) queueWndInc(st *stream) {
	s.wndIncMu.Lock()
	st.wndIncNext = nil
	if s.wndIncTail != nil {
		s.wndIncTail.wndIncNext = st
	} else {
		s.wndIncHead = st
	}
	s.wndIncTail = st
	s.wndIncMu.Unlock()

	select {
	case s.wndIncWake <- struct{}{}:
	default:
	}
}

func (s *session) clearPendingWndInc() {
	s.wndIncMu.Lock()
	head := s.wndIncHead
	s.wndIncHead, s.wndIncTail = nil, nil
	s.wndIncMu.Unlock()
	for st := head; st != nil; {
		next := st.wndIncNext
		st.wndIncNext = nil
		st = next
	}
}

func (s *session) drainPendingWndInc(wndinc *frame.WndInc) error {
	s.wndIncMu.Lock()
	head := s.wndIncHead
	s.wndIncHead, s.wndIncTail = nil, nil
	s.wndIncMu.Unlock()

	var err error
	for st := head; st != nil; {
		next := st.wndIncNext
		st.wndIncNext = nil
		inc := st.recvConsumed.Swap(0)
		if err == nil && inc > 0 && !st.inboundFin.Load() {
			if packErr := wndinc.Pack(st.id, inc); packErr != nil {
				err = newErr(InternalError, fmt.Errorf("failed to pack WNDINC frame: %v", packErr))
			} else {
				err = fromFrameError(s.framer.WriteFrame(wndinc))
			}
		}
		st = next
	}
	return err
}

func (s *session) writer() {
	defer s.recoverPanic("writer()")
	defer s.clearPendingWndInc()
	var pendingErrs [64]chan error
	var wndinc frame.WndInc
	for {
		var req writeReq
		hasReq := false
		select {
		case req = <-s.writeFrames:
			hasReq = true
		case <-s.wndIncWake:
		case <-s.dead:
			return
		}

		bw := writeBufPool.Get().(*bufio.Writer)
		bw.Reset(s.transport)
		s.writeTarget.w = bw

		// Write any queued data/control frames and coalesce all pending WNDINC
		// updates into a single buffered Flush().
		nPending := 0
		batchCount := 0
		var err error
		for {
			if !hasReq {
				select {
				case req = <-s.writeFrames:
					hasReq = true
				default:
				}
			}
			if !hasReq {
				break
			}
			err = fromFrameError(s.framer.WriteFrame(req.f))
			if req.err != nil {
				pendingErrs[nPending] = req.err
				nPending++
			}
			batchCount++
			hasReq = false
			if err != nil || batchCount == len(pendingErrs) {
				break
			}
		}

		if err == nil {
			err = s.drainPendingWndInc(&wndinc)
		}

		if err == nil && bw.Buffered() > 0 {
			err = fromFrameError(bw.Flush())
		}

		s.writeTarget.w = nil
		bw.Reset(nil)
		writeBufPool.Put(bw)

		for i := range nPending {
			pendingErrs[i] <- err
			pendingErrs[i] = nil
		}

		if err != nil {
			// any write error kills the session
			_ = s.die(err)
		}
	}
}

// reader() reads frames from the underlying transport and handles passes them to handleFrame
func (s *session) reader() {
	defer s.recoverPanic("reader()")
	for {
		f, err := s.framer.ReadFrame()
		if err != nil {
			err = fromFrameError(err)
			if err == io.EOF {
				_ = s.die(eofPeer)
			} else {
				_ = s.die(err)
			}
			return
		}
		// any error encountered while handling a frame must
		// cause the reader to terminate immediately in order
		// to prevent further data on the transport from being processed
		// when the session is now in a possibly illegal state
		if err := s.handleFrame(f); err != nil {
			_ = s.die(err)
			return
		}
		select {
		case <-s.dead:
			return
		default:
		}
	}
}

func (s *session) recoverPanic(prefix string) {
	if r := recover(); r != nil {
		_ = s.die(newErr(InternalError, fmt.Errorf("%s panic: %v", prefix, r)))
	}
}

func (s *session) handleFrame(rf frame.Frame) error {
	switch f := rf.(type) {
	case *frame.Data:
		if f.Syn() {
			// starting a new stream is a sepcial case
			return s.handleSyn(f)
		}

		str := s.getStream(f.StreamId())
		if str == nil {
			// Diverging from the HTTP2 spec here. If we receive a FIN on a
			// a stream that doesn't exist, we'll just ignore it. This allows
			// stream.Close() to fully deallocate a stream without worrying
			// about a buggy implementation on the remote side keeping
			// memory allocated.
			// XXX: maybe remove this by having the stream just dellocate its
			// buffer and then a max open streams cap will take care of the memory attack
			if f.Length() == 0 && f.Fin() {
				return nil
			}

			// if we get a data frame on a non-existent connection, we still
			// need to read out the frame body so that the stream stays in a
			// good state.
			if _, err := io.CopyN(io.Discard, f.Reader(), int64(f.Length())); err != nil {
				return err
			}

			// DATA frames on closed connections are just stream-level errors
			fRst := new(frame.Rst)
			if err := fRst.Pack(f.StreamId(), frame.ErrorCode(StreamClosed)); err != nil {
				return newErr(InternalError, fmt.Errorf("failed to pack data on closed stream RST: %v", err))
			}
			_ = s.writeFrameAsync(fRst)
			return nil
		}
		return str.handleStreamData(f)

	case *frame.Rst:
		// delegate to the stream to handle these frames
		if str := s.getStream(f.StreamId()); str != nil {
			return str.handleStreamRst(f)
		}
	case *frame.WndInc:
		// delegate to the stream to handle these frames
		if str := s.getStream(f.StreamId()); str != nil {
			return str.handleStreamWndInc(f)
		}

	case *frame.GoAway:
		s.remote.goneAway.Store(1)

		// read out at most 1 MB of debug output
		r := io.LimitedReader{R: f.Debug(), N: 0x100000}
		debug, err := io.ReadAll(&r)
		if err != nil {
			return err
		}

		// discard remaining debug output
		if _, err = io.Copy(io.Discard, &r); err != nil {
			return err
		}

		// XXX: This races with shutdown.
		//      If the remote also sends a GOAWAY at the same time we do, this
		//      may or may not get set before `Wait` is able to read it. We're
		//      at least guaranteed that it won't induce a panic through
		//      partially-written interfaces though.
		s.remoteDebug.Store(remoteDebug{
			err:       &muxadoError{ErrorCode(f.ErrorCode()), errors.New(string(debug))},
			lastBytes: debug,
		})

		// close streams unhandled by the remote side
		lastId := f.LastStreamId()
		s.streams.Each(func(id frame.StreamId, str streamPrivate) {
			// close all streams that we opened above the last handled id
			sid := frame.StreamId(str.Id())
			if s.isLocal(sid) && sid > lastId {
				str.closeWith(remoteGoneAway)
			}
		})

	case *frame.Unknown:
		// unknown frame types ignored
		if _, err := io.CopyN(io.Discard, f.PayloadReader(), int64(f.Length())); err != nil {
			return err
		}

	default:
		panic("unhandled frame type")
	}
	return nil
}

func (s *session) handleSyn(f *frame.Data) (err error) {
	// if we're going away, refuse new streams
	if s.local.goneAway.Load() == 1 {
		rstF := new(frame.Rst)
		if err := rstF.Pack(f.StreamId(), frame.ErrorCode(StreamRefused)); err != nil {
			return newErr(InternalError, fmt.Errorf("failed to pack stream refused RST: %v", err))
		}
		_ = s.writeFrameAsync(rstF)
		return
	}

	if s.isLocal(f.StreamId()) {
		err := fmt.Errorf("initiated stream id has wrong parity for remote endpoint: 0x%x", f.StreamId())
		return newErr(ProtocolError, err)
	}

	// A SYN for a stream id that is already open is a protocol violation.
	// If we let it through, streams.Set would silently replace the existing
	// entry in the map, leaking a stream.
	if existing := s.getStream(f.StreamId()); existing != nil {
		return newErr(ProtocolError, fmt.Errorf("received SYN for already-open stream id: 0x%x", f.StreamId()))
	}

	// update last remote id
	s.remote.lastId.Store(uint32(f.StreamId()))

	// make the new stream
	str := s.config.newStream(s, f.StreamId(), s.config.MaxWindowSize, f.Fin(), false)

	// add it to the stream map
	if !s.streams.Set(f.StreamId(), str) {
		// race with die, abandon this stream
		str.closeWith(sessionClosed)
		return closeError
	}

	// put the new stream on the accept queue
	var retry bool
RETRY:
	if !s.accept.push(str) {
		// The accept queue is full.
		//
		// The Go scheduler can put you into a place where there are goroutines
		// waiting to accept from the full channel but this Goroutine is hogging
		// the CPU and would continuously read new streams and throw them away
		// We tell the runtime to sleep this goroutine for a short amount of time
		// in order to let other goroutines run.
		//
		// The use of time.Sleep + goto instead of using time.After() in the select
		// statement is to avoid a memory alloc in the hot path
		if !retry {
			retry = true
			time.Sleep(time.Millisecond)
			goto RETRY
		}
		// accept queue is full
		rstF := new(frame.Rst)
		if err := rstF.Pack(f.StreamId(), frame.ErrorCode(AcceptQueueFull)); err != nil {
			return newErr(InternalError, fmt.Errorf("failed to pack accept overflow RST: %v", err))
		}
		_ = s.writeFrameAsync(rstF)

		// The remote has been told that the stream is gone, and the
		// application will never be given it, so nothing would ever remove
		// it from the session: forget it now. Whatever the remote has
		// already sent on it is answered like data for any closed stream.
		str.closeWith(newErr(AcceptQueueFull, errors.New("accept queue full")))

		// the SYN's payload still has to be consumed to get to the next frame
		_, err := io.Copy(io.Discard, f.Reader())
		return err
	}

	// handle the stream data
	return str.handleStreamData(f)
}

func (s *session) getStream(id frame.StreamId) streamPrivate {
	// find the stream in the stream map
	str, _ := s.streams.Get(id)
	return str
}
