package muxado

import (
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"golang.ngrok.com/muxado/v2/frame"
)

var (
	zeroTime         time.Time
	resetRemoveDelay = 5 * time.Second
	closeError       = newErr(StreamClosed, errors.New("stream closed"))
)

const (
	halfClosedInbound  = 0x1
	halfClosedOutbound = 0x2
	fullyClosed        = 0x3
)

type stream struct {
	synOnce    uint32    // == 0 only if we should send a syn on the next data frame
	recvWindow uint32    // remaining space in the recv buffer
	resetOnce  sync.Once // == 1 only if we sent a reset to close this connection

	// just for embedding purposes to avoid heap alloc, use 'window' and 'buf'
	windowImpl condWindow
	bufImpl    inboundBuffer

	id             frame.StreamId // stream id (const)
	session        sessionPrivate // the parent session (const)
	buf            buffer         // buffer for data coming in from the remote side
	window         windowManager  // manages the outbound window
	writer         sync.Mutex     // only one writer at a time
	deadlineMu     sync.Mutex     // protects writeDeadline; never held while blocking
	writeDeadline  time.Time      // deadline for writes
	windowSize     uint32         // max window size
	frData         *frame.Data    // data frame used in writes (protected by writer mutex)
	frDataImpl     frame.Data     // what frData points to until a write gives up on it
	halfCloseMutex sync.Mutex     // synchornizes access to half-close tracking state
	closedState    uint8          // used for determining when both in/out streams are closed
}

// private interface for Streams to call Sessions
type sessionPrivate interface {
	Session
	writeFrame(frame.Frame, time.Time) error
	writeFrameAsync(frame.Frame) error
	die(error) error
	removeStream(frame.StreamId)
}

// //////////////////////////////
// public interface
// //////////////////////////////

// newStream makes a stream. fin reports whether the remote's SYN also carried a
// FIN. It is not used here: a FIN only ends what the remote sends, which
// handleStreamData records when it handles that first frame, and this side can
// still write.
func newStream(sess sessionPrivate, id frame.StreamId, windowSize uint32, fin bool, init bool) streamPrivate {
	str := &stream{
		id:         id,
		session:    sess,
		windowSize: windowSize,
		recvWindow: windowSize,
	}
	if !init {
		str.synOnce = 1
	}
	str.windowImpl.Init(int(windowSize))
	str.window = &str.windowImpl
	str.bufImpl.Init(int(windowSize))
	str.buf = &str.bufImpl
	str.frData = &str.frDataImpl
	return str
}

func (s *stream) Write(buf []byte) (n int, err error) {
	return s.write(buf, false)
}

func (s *stream) Read(buf []byte) (int, error) {
	// read from the buffer
	n, err := s.buf.Read(buf)
	if n > 0 {
		/*
			maxWinSize := s.windowSize
			recvWindow := atomic.AddUint32(&s.recvWindow, ^uint32(n-1))
			if recvWindow < maxWinSize/2 {
				if atomic.CompareAndSwapUint32(&s.recvWindow, recvWindow, maxWinSize) {
					s.sendWindowUpdate(maxWinSize - recvWindow)
				}
			}
		*/
		s.sendWindowUpdate(uint32(n))
	}
	return n, err
}

// Close closes the stream in a manner that attempts to emulate a net.Conn's Close():
//   - It calls CloseWrite() to half-close the stream on the remote side
//   - It calls closeWith() so that all future Read/Write operations will fail
//   - If the stream receives another STREAM_DATA frame (except an empty one with a FIN)
//     from the remote side, it will send a STREAM_RST with a CANCELED error code
func (s *stream) Close() error {
	_ = s.bufImpl.Close()
	_ = s.CloseWrite()
	s.closeWith(closeError)
	return nil
}

func (s *stream) SetDeadline(deadline time.Time) (err error) {
	if err = s.SetReadDeadline(deadline); err != nil {
		return
	}
	if err = s.SetWriteDeadline(deadline); err != nil {
		return
	}
	return
}

func (s *stream) SetReadDeadline(dl time.Time) error {
	s.buf.SetDeadline(dl)
	return nil
}

// SetWriteDeadline sets the deadline for future writes and for a Write that
// is waiting for window. It does not wait for a Write in progress.
func (s *stream) SetWriteDeadline(dl time.Time) error {
	s.deadlineMu.Lock()
	s.writeDeadline = dl
	s.deadlineMu.Unlock()
	// wake a Write waiting for window, so that it sees the new deadline
	s.windowImpl.poke()
	return nil
}

func (s *stream) getWriteDeadline() time.Time {
	s.deadlineMu.Lock()
	defer s.deadlineMu.Unlock()
	return s.writeDeadline
}

func (s *stream) CloseWrite() error {
	_, err := s.write([]byte{}, true)
	return err
}

func (s *stream) Id() uint32 {
	return uint32(s.id)
}

func (s *stream) Session() Session {
	return s.session
}

func (s *stream) LocalAddr() net.Addr {
	return s.session.LocalAddr()
}

func (s *stream) RemoteAddr() net.Addr {
	return s.session.RemoteAddr()
}

// ///////////////////////////////////
// session's stream interface
// ///////////////////////////////////
func (s *stream) handleStreamData(f *frame.Data) error {
	// skip writing for zero-length frames (typically for sending FIN)
	if f.Length() > 0 {
		// write the data into the buffer
		if _, err := s.buf.ReadFrom(f.Reader()); err != nil {
			switch err {
			case errBufferFull:
				s.resetWith(FlowControlError, flowControlViolated)
			case closeError:
				// We're trying to emulate net.Conn's Close() behavior where we close our side of the connection,
				// and if we get any more frames from the other side, we RST it.
				s.resetWith(StreamClosed, streamClosed)
			case errBufferClosed:
				// there was already an error set
				s.resetWith(StreamClosed, streamClosed)
			default:
				// the transport returned some sort of IO error
				return err
			}
		}
	}
	if f.Fin() {
		s.buf.SetError(io.EOF)
		s.maybeRemove(halfClosedInbound)
	}
	return nil
}

func (s *stream) handleStreamRst(f *frame.Rst) error {
	s.closeWith(newErr(ErrorCode(f.ErrorCode()), fmt.Errorf("Stream reset by peer with remote error code: %d", f.ErrorCode())))
	return nil
}

func (s *stream) handleStreamWndInc(f *frame.WndInc) error {
	s.window.Increment(int(f.WindowIncrement()))
	return nil
}

func (s *stream) closeWith(err error) {
	s.window.SetError(err)
	s.buf.SetError(err)
	s.removeFromSession()
}

////////////////////////////////
// internal methods
////////////////////////////////

func (s *stream) removeFromSession() {
	s.session.removeStream(s.id)
}

func (s *stream) closeWithAndRemoveLater(err error) {
	s.window.SetError(err)
	s.buf.SetError(err)
	time.AfterFunc(resetRemoveDelay, s.removeFromSession)
}

func (s *stream) maybeRemove(closeFlag uint8) {
	s.halfCloseMutex.Lock()
	s.closedState |= closeFlag
	remove := s.closedState == fullyClosed
	s.halfCloseMutex.Unlock()

	if remove {
		s.removeFromSession()
	}
}

func (s *stream) resetWith(errorCode ErrorCode, resetErr error) {
	// only ever send one reset
	s.resetOnce.Do(func() {
		// close the stream
		s.closeWithAndRemoveLater(resetErr)

		// make the reset frame
		rst := new(frame.Rst)
		if err := rst.Pack(s.id, frame.ErrorCode(errorCode)); err != nil {
			_ = s.session.die(newErr(InternalError, fmt.Errorf("failed to pack RST frame: %v", err)))
			return
		}

		// need write lock to make sure no data frames get sent after we send the reset
		s.writer.Lock()
		defer s.writer.Unlock()

		// send it
		_ = s.session.writeFrame(rst, zeroTime)
	})
}

func (s *stream) write(buf []byte, fin bool) (n int, err error) {
	// a write call can pass a buffer larger that we can send in a single frame
	// only allow one writer at a time to prevent interleaving frames from concurrent writes
	s.writer.Lock()

	bufSize := len(buf)
	bytesRemaining := bufSize
	for bytesRemaining > 0 || fin {
		// figure out the most we can write in a single frame
		writeReqSize := min(0x00FFFFFF, bytesRemaining)

		// and then reduce that to however much is available in the window
		// this waits until window is available and may not return all that we asked for
		var writeSize int
		if writeSize, err = s.takeWindow(writeReqSize); err != nil {
			s.writer.Unlock()
			return
		}

		// calculate the slice of the buffer we'll write
		start, end := n, n+writeSize

		// only send fin for the last frame
		finFlag := fin && end == bufSize

		// The first frame that the stream sends opens it. Decide whether
		// this is that frame only now, under the writer lock and once it
		// has window: a Write that gives up while waiting for window, or
		// that loses the race for the lock, must leave the SYN for the
		// frame that is actually sent first.
		synFlag := atomic.CompareAndSwapUint32(&s.synOnce, 0, 1)

		// make the frame
		if err = s.frData.Pack(s.id, buf[start:end], finFlag, synFlag); err != nil {
			err = newErr(InternalError, fmt.Errorf("failed to pack DATA frame: %v", err))
			s.writer.Unlock()
			return
		}

		// write the frame
		if err = s.session.writeFrame(s.frData, s.getWriteDeadline()); err != nil {
			// writeFrame gives up on a timeout or when the session dies,
			// but the session's writer may already have the frame and still
			// be writing it out. Leave that frame to the writer and pack
			// the next one in a new frame, so this stream never changes a
			// frame header while it is on its way to the transport.
			s.frData = new(frame.Data)
			s.writer.Unlock()
			return
		}

		// update our counts
		n += writeSize
		bytesRemaining -= writeSize

		if finFlag {
			s.window.SetError(streamClosed)
			s.maybeRemove(halfClosedOutbound)

			// handles the empty buffer with fin case
			fin = false
		}
	}

	s.writer.Unlock()
	return
}

// takeWindow takes up to want bytes of send window. If there is none, it
// waits for the remote to grant more until the write deadline passes or the
// window fails (the stream is reset or the session dies). Nothing is taken
// unless it returns a nil error.
func (s *stream) takeWindow(want int) (int, error) {
	for {
		got, ready, err := s.windowImpl.tryDecrement(want)
		if err != nil || got > 0 || want == 0 {
			return got, err
		}

		// Out of window. SetWriteDeadline signals ready, which exists now,
		// so a deadline set from here on wakes us. Check one set before it
		// existed.
		dl := s.getWriteDeadline()
		if dl.IsZero() {
			<-ready
			continue
		}
		d := time.Until(dl)
		if d <= 0 {
			return 0, writeTimeout
		}
		t := getTimer(d)
		select {
		case <-ready:
			putTimer(t)
		case <-t.C:
			// the deadline may have been moved later while this was waiting
			// to be woken; look again, and time out above if it was not
			putTimer(t)
		}
	}
}

// sendWindowUpdate sends a window increment frame
// with the given increment
func (s *stream) sendWindowUpdate(inc uint32) {
	// send a window update
	var wndinc frame.WndInc
	if err := wndinc.Pack(s.id, inc); err != nil {
		_ = s.session.die(newErr(InternalError, fmt.Errorf("failed to pack WNDINC frame: %v", err)))
		return
	}
	_ = s.session.writeFrameAsync(&wndinc)
}
