package muxado

import (
	"encoding/binary"
	"io"
	"math/rand/v2"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultHeartbeatInterval             = 10 * time.Second
	defaultHeartbeatTolerance            = 15 * time.Second
	defaultStreamType         StreamType = 0xFFFFFFFF
)

type HeartbeatSession interface {
	TypedStreamSession
	// Beat returns the duration of the next heartbeat, and a bool indicating if
	// it was received
	Beat() (time.Duration, bool)
	Start()
	SetInterval(d time.Duration)
	SetTolerance(d time.Duration)
}

type HeartbeatConfig struct {
	Interval  time.Duration
	Tolerance time.Duration
	Type      StreamType
}

func NewHeartbeatConfig() *HeartbeatConfig {
	return &HeartbeatConfig{
		Interval:  defaultHeartbeatInterval,
		Tolerance: defaultHeartbeatTolerance,
		Type:      defaultStreamType,
	}
}

type Heartbeat struct {
	// atomically accessed, must be first in structure for ARM/x86 alignment
	interval  int64
	tolerance int64

	TypedStreamSession
	config    HeartbeatConfig
	closed    chan struct{} // closed by Close
	closeOnce sync.Once
	cb        func(time.Duration, bool)

	onDemand chan chan time.Duration
}

// NewHeartbeat creates a heartbeat stream.
// The provided callback will be called on each heartbeat
// with the heartbeat duration, as well as whether this was
// a timeout or not. Being called with '(0, true)'
// indicates a timeout.
func NewHeartbeat(sess TypedStreamSession, cb func(time.Duration, bool), config *HeartbeatConfig) *Heartbeat {
	if config == nil {
		config = NewHeartbeatConfig()
	}
	return &Heartbeat{
		TypedStreamSession: sess,
		config:             *config,
		closed:             make(chan struct{}),
		cb:                 cb,
		interval:           int64(config.Interval),
		tolerance:          int64(config.Tolerance),

		onDemand: make(chan chan time.Duration),
	}
}

func (h *Heartbeat) Accept() (net.Conn, error) {
	return h.AcceptTypedStream()
}

func (h *Heartbeat) Beat() (time.Duration, bool) {
	_, tolerance := h.getDurations()
	timeout := time.After(tolerance)
	respChan := make(chan time.Duration, 1)
	select {
	case <-timeout:
		return 0, false
	case h.onDemand <- respChan:
	}
	select {
	case <-timeout:
		return 0, false
	case latency := <-respChan:
		return latency, true
	}
}

func (h *Heartbeat) AcceptStream() (Stream, error) {
	return h.TypedStreamSession.AcceptTypedStream()
}

func (h *Heartbeat) SetInterval(d time.Duration) {
	atomic.StoreInt64(&h.interval, int64(d))
}

func (h *Heartbeat) SetTolerance(d time.Duration) {
	atomic.StoreInt64(&h.tolerance, int64(d))
}

func (h *Heartbeat) Close() error {
	h.closeOnce.Do(func() { close(h.closed) })
	return h.TypedStreamSession.Close()
}

func (h *Heartbeat) AcceptTypedStream() (TypedStream, error) {
	for {
		str, err := h.TypedStreamSession.AcceptTypedStream()
		if err != nil {
			return nil, err
		}
		if str.StreamType() != h.config.Type {
			return str, nil
		}
		go h.responder(str)
	}
}

func (h *Heartbeat) Start() {
	mark := make(chan time.Duration)
	go h.requester(mark)
	go h.check(mark)
}

func (h *Heartbeat) check(mark chan time.Duration) {
	interval, tolerance := h.getDurations()
	t := time.NewTimer(interval + tolerance)
	defer t.Stop()
	timedOut := false // the timer has fired and not been reset since
	for {
		select {
		case <-t.C:
			// timed out waiting for a response!
			h.cb(0, true)
			if mark == nil {
				// the requester has stopped: no beat will ever reset the
				// timer, so there is nothing more to report
				return
			}
			timedOut = true

		case dur, ok := <-mark:
			if !ok {
				// The requester has stopped: the session died, or the
				// heartbeat stream failed while the session lives on. No
				// more marks can come. Still report the missed beat as a
				// timeout when it is due, as before, since callers act on
				// it, then return instead of waiting for ever.
				if timedOut {
					return
				}
				mark = nil
				continue
			}
			h.cb(dur, false)
			interval, tolerance := h.getDurations()

			t.Reset(interval + tolerance)
			timedOut = false

		case <-h.closed:
			return
		}
	}
}

func (h *Heartbeat) getDurations() (time.Duration, time.Duration) {
	return time.Duration(atomic.LoadInt64(&h.interval)), time.Duration(atomic.LoadInt64(&h.tolerance))
}

func (h *Heartbeat) requester(mark chan time.Duration) {
	defer close(mark)

	// open a new stream for the heartbeat
	stream, err := h.OpenTypedStream(h.config.Type)
	if err != nil {
		return
	}
	defer func() {
		_ = stream.Close()
	}()

	interval, _ := h.getDurations()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// send heartbeats and then check that we got them back
	for {
		var respChan chan time.Duration
		select {
		case respChan = <-h.onDemand:
		case <-ticker.C:
			// Make sure we're always using an up-to-date heartbeat interval
			interval, _ := h.getDurations()
			ticker.Reset(interval)
		}

		start := time.Now()
		// assign a new random value to echo
		id := uint32(rand.Int32())
		if err := binary.Write(stream, binary.BigEndian, id); err != nil {
			return
		}
		var respId uint32
		if err := binary.Read(stream, binary.BigEndian, &respId); err != nil {
			return
		}
		if id != respId {
			return
		}

		latency := time.Since(start)

		// record the time
		if respChan != nil {
			respChan <- latency
		} else {
			// check stops reading marks once Close is called
			select {
			case mark <- latency:
			case <-h.closed:
				return
			}
		}
	}
}

func (h *Heartbeat) responder(s Stream) {
	// Once the requester stops, close our side too, so that the stream is
	// removed from the session instead of staying half-open until the
	// session ends.
	defer func() { _ = s.Close() }()

	// read the next heartbeat id and respond
	buf := make([]byte, 4)
	for {
		_, err := io.ReadFull(s, buf)
		if err != nil {
			return
		}
		_, err = s.Write(buf)
		if err != nil {
			return
		}
	}
}
