package frame

import "io"

const goAwayFrameLength = 8

type GoAway struct {
	common
	debugToWrite []byte
	debugToRead  io.LimitedReader
}

func (f *GoAway) LastStreamId() StreamId {
	// the top bit is reserved and ignored, as in the frame header
	return StreamId(order.Uint32(f.body()) & streamMask)
}

func (f *GoAway) ErrorCode() ErrorCode {
	return ErrorCode(order.Uint32(f.body()[4:]))
}

func (f *GoAway) Debug() io.Reader {
	return &f.debugToRead
}

func (f *GoAway) readFrom(rd io.Reader) error {
	if f.length < goAwayFrameLength {
		return frameSizeError(f.length, "GOAWAY")
	}
	if _, err := io.ReadFull(rd, f.body()[:goAwayFrameLength]); err != nil {
		return err
	}
	if f.StreamId() != 0 {
		return protoError("GOAWAY stream id must be zero, not: %d", f.StreamId())
	}
	f.debugToRead.R = rd
	// subtract out what we just read with io.ReadFull above
	f.debugToRead.N = int64(f.Length()) - goAwayFrameLength
	return nil
}

func (f *GoAway) writeTo(wr io.Writer) (err error) {
	if err = f.common.writeTo(wr, goAwayFrameLength); err != nil {
		return
	}
	if _, err = wr.Write(f.debugToWrite); err != nil {
		return err
	}
	return
}

func (f *GoAway) Pack(lastStreamId StreamId, errCode ErrorCode, debug []byte) (err error) {
	if err = lastStreamId.valid(); err != nil {
		return
	}
	if err = f.pack(TypeGoAway, goAwayFrameLength+len(debug), 0, 0); err != nil {
		return
	}
	order.PutUint32(f.body(), uint32(lastStreamId))
	order.PutUint32(f.body()[4:], uint32(errCode))
	f.debugToWrite = debug
	return nil
}
