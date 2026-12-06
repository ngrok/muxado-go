package muxado_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"

	muxado "golang.ngrok.com/muxado/v2"
)

const (
	benchIOBufSize    = 32 * 1024
	benchMaxChunkSize = 64 * 1024
	benchWindowSize   = 256 * 1024
	benchAcceptBack   = 256
)

var (
	benchSourceBuf = bytes.Repeat([]byte("0123456789abcdef"), benchMaxChunkSize/16)
	benchBufPool   = sync.Pool{
		New: func() any {
			buf := make([]byte, benchIOBufSize)
			return &buf
		},
	}
)

// BenchmarkStreamEcho measures ephemeral stream latency, throughput, and
// allocations (open stream -> write & read echoed payload -> close) over
// plaintext loopback TCP.
//
// Sub-benchmark names follow benchstat's key=value convention:
//
//	benchstat -row /payload,/streams old.txt new.txt
func BenchmarkStreamEcho(b *testing.B) {
	scenarios := []struct {
		payloadName string
		payloadSize int64
		streams     int
	}{
		{"1B", 1, 1},
		{"1B", 1, 8},
		{"1B", 1, 64},
		{"1B", 1, 256},

		{"1KB", 1024, 1},
		{"1KB", 1024, 8},
		{"1KB", 1024, 64},
		{"1KB", 1024, 256},

		{"64KB", 64 * 1024, 1},
		{"64KB", 64 * 1024, 8},
		{"64KB", 64 * 1024, 64},

		{"1MB", 1024 * 1024, 1},
		{"1MB", 1024 * 1024, 8},
		{"1MB", 1024 * 1024, 64},
	}

	for _, sc := range scenarios {
		name := fmt.Sprintf("payload=%s/streams=%d", sc.payloadName, sc.streams)
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			clientSess, serverSess := newBenchSessions(b)

			var closing atomic.Bool
			var serverWg sync.WaitGroup
			serverWg.Add(1)
			go func() {
				defer serverWg.Done()
				serveEcho(b, serverSess, sc.payloadSize, &closing)
			}()

			b.Cleanup(func() {
				closing.Store(true)
				_ = clientSess.Close()
				_ = serverSess.Close()
				serverWg.Wait()
			})

			b.SetBytes(sc.payloadSize * int64(sc.streams) * 2)

			for b.Loop() {
				if b.Failed() {
					break
				}
				var wg sync.WaitGroup
				wg.Add(sc.streams)
				start := make(chan struct{})
				for range sc.streams {
					go func() {
						defer wg.Done()
						<-start
						str, err := clientSess.OpenStream()
						if err != nil {
							b.Errorf("OpenStream failed: %v", err)
							return
						}

						readDone := make(chan struct{})
						go func() {
							defer close(readDone)
							if err := discardN(str, sc.payloadSize); err != nil {
								b.Errorf("client read failed: %v", err)
							}
						}()

						if err := writeN(str, sc.payloadSize, benchIOBufSize); err != nil {
							b.Errorf("client write failed: %v", err)
							_ = str.Close()
							<-readDone
							return
						}

						<-readDone
						_ = str.Close()
					}()
				}
				close(start)
				wg.Wait()
			}
		})
	}
}

// BenchmarkStreamThroughput measures steady-state unidirectional bulk transfer
// on persistent streams across write/read chunk sizes and stream concurrency.
func BenchmarkStreamThroughput(b *testing.B) {
	scenarios := []struct {
		chunkName string
		chunkSize int
		streams   int
	}{
		{"1KB", 1024, 1},
		{"1KB", 1024, 8},
		{"1KB", 1024, 64},

		{"32KB", 32 * 1024, 1},
		{"32KB", 32 * 1024, 8},
		{"32KB", 32 * 1024, 64},

		{"64KB", 64 * 1024, 1},
		{"64KB", 64 * 1024, 8},
	}

	const baseTotalBytes int64 = 1024 * 1024

	for _, sc := range scenarios {
		name := fmt.Sprintf("chunk=%s/streams=%d", sc.chunkName, sc.streams)
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			clientSess, serverSess := newBenchSessions(b)
			clientStreams, serverStreams := openPersistentStreams(b, clientSess, serverSess, sc.streams)

			totalBytes := max(baseTotalBytes, int64(sc.streams)*int64(sc.chunkSize))
			perStreamBytes := totalBytes / int64(sc.streams)
			totalBytes = perStreamBytes * int64(sc.streams)

			var closing atomic.Bool
			var serverWg sync.WaitGroup
			serverDone := make([]chan struct{}, sc.streams)
			for i, s := range serverStreams {
				ch := make(chan struct{}, 1)
				serverDone[i] = ch
				serverWg.Add(1)
				go func(str muxado.Stream, done chan struct{}) {
					defer serverWg.Done()
					defer close(done)
					buf := make([]byte, sc.chunkSize)
					for {
						if err := discardNWithBuf(str, perStreamBytes, buf); err != nil {
							if !closing.Load() {
								b.Errorf("server drain failed: %v", err)
							}
							return
						}
						done <- struct{}{}
					}
				}(s, ch)
			}

			if sc.streams == 1 {
				b.Cleanup(func() {
					closing.Store(true)
					_ = clientSess.Close()
					_ = serverSess.Close()
					serverWg.Wait()
				})

				b.SetBytes(totalBytes)
				str := clientStreams[0]
				done := serverDone[0]
				for b.Loop() {
					if b.Failed() {
						break
					}
					if err := writeN(str, perStreamBytes, sc.chunkSize); err != nil {
						b.Fatalf("client write failed: %v", err)
					}
					if _, ok := <-done; !ok {
						b.Fatal("server drain exited unexpectedly")
					}
				}
				return
			}

			var workerWg sync.WaitGroup
			workCh := make([]chan struct{}, sc.streams)
			doneCh := make(chan struct{}, sc.streams)
			for i := range sc.streams {
				workCh[i] = make(chan struct{}, 1)
				workerWg.Add(1)
				go func(str muxado.Stream, work <-chan struct{}, srvDone <-chan struct{}) {
					defer workerWg.Done()
					for range work {
						if err := writeN(str, perStreamBytes, sc.chunkSize); err != nil {
							if !closing.Load() {
								b.Errorf("client write failed: %v", err)
							}
							doneCh <- struct{}{}
							continue
						}
						if _, ok := <-srvDone; !ok && !closing.Load() {
							b.Errorf("server drain exited unexpectedly")
						}
						doneCh <- struct{}{}
					}
				}(clientStreams[i], workCh[i], serverDone[i])
			}

			b.Cleanup(func() {
				closing.Store(true)
				for _, ch := range workCh {
					close(ch)
				}
				_ = clientSess.Close()
				_ = serverSess.Close()
				workerWg.Wait()
				serverWg.Wait()
			})

			b.SetBytes(totalBytes)
			for b.Loop() {
				if b.Failed() {
					break
				}
				for _, ch := range workCh {
					ch <- struct{}{}
				}
				for range sc.streams {
					<-doneCh
				}
			}
		})
	}
}

// BenchmarkStreamPingPong measures steady-state request/response RTT and
// multiplexed small-frame contention on persistent streams.
func BenchmarkStreamPingPong(b *testing.B) {
	scenarios := []struct {
		payloadName string
		payloadSize int64
		streams     int
	}{
		{"64B", 64, 1},
		{"64B", 64, 8},
		{"64B", 64, 64},

		{"1KB", 1024, 1},
		{"1KB", 1024, 8},
		{"1KB", 1024, 64},

		{"32KB", 32 * 1024, 1},
		{"32KB", 32 * 1024, 8},
		{"32KB", 32 * 1024, 64},
	}

	for _, sc := range scenarios {
		name := fmt.Sprintf("payload=%s/streams=%d", sc.payloadName, sc.streams)
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			clientSess, serverSess := newBenchSessions(b)
			clientStreams, serverStreams := openPersistentStreams(b, clientSess, serverSess, sc.streams)

			var closing atomic.Bool
			var serverWg sync.WaitGroup
			for _, s := range serverStreams {
				serverWg.Add(1)
				go func(str muxado.Stream) {
					defer serverWg.Done()
					buf := make([]byte, min(sc.payloadSize, benchIOBufSize))
					for {
						if err := echoNWithBuf(str, sc.payloadSize, buf); err != nil {
							if !closing.Load() {
								b.Errorf("server echo failed: %v", err)
							}
							return
						}
					}
				}(s)
			}

			if sc.streams == 1 {
				b.Cleanup(func() {
					closing.Store(true)
					_ = clientSess.Close()
					_ = serverSess.Close()
					serverWg.Wait()
				})

				b.SetBytes(sc.payloadSize * 2)
				str := clientStreams[0]
				readBuf := make([]byte, min(sc.payloadSize, benchIOBufSize))
				for b.Loop() {
					if b.Failed() {
						break
					}
					if err := writeN(str, sc.payloadSize, benchIOBufSize); err != nil {
						b.Fatalf("client write failed: %v", err)
					}
					if err := discardNWithBuf(str, sc.payloadSize, readBuf); err != nil {
						b.Fatalf("client read failed: %v", err)
					}
				}
				return
			}

			var workerWg sync.WaitGroup
			workCh := make([]chan struct{}, sc.streams)
			doneCh := make(chan struct{}, sc.streams)
			for i := range sc.streams {
				workCh[i] = make(chan struct{}, 1)
				workerWg.Add(1)
				go func(str muxado.Stream, work <-chan struct{}) {
					defer workerWg.Done()
					readBuf := make([]byte, min(sc.payloadSize, benchIOBufSize))
					for range work {
						if err := writeN(str, sc.payloadSize, benchIOBufSize); err != nil {
							if !closing.Load() {
								b.Errorf("client write failed: %v", err)
							}
							doneCh <- struct{}{}
							continue
						}
						if err := discardNWithBuf(str, sc.payloadSize, readBuf); err != nil {
							if !closing.Load() {
								b.Errorf("client read failed: %v", err)
							}
						}
						doneCh <- struct{}{}
					}
				}(clientStreams[i], workCh[i])
			}

			b.Cleanup(func() {
				closing.Store(true)
				for _, ch := range workCh {
					close(ch)
				}
				_ = clientSess.Close()
				_ = serverSess.Close()
				workerWg.Wait()
				serverWg.Wait()
			})

			b.SetBytes(sc.payloadSize * int64(sc.streams) * 2)
			for b.Loop() {
				if b.Failed() {
					break
				}
				for _, ch := range workCh {
					ch <- struct{}{}
				}
				for range sc.streams {
					<-doneCh
				}
			}
		})
	}
}

// BenchmarkStreamOpenClose measures stream lifecycle churn (open, SYN+FIN
// delivery, accept, EOF drain, and close teardown).
func BenchmarkStreamOpenClose(b *testing.B) {
	for _, streams := range []int{1, 16, 64} {
		b.Run(fmt.Sprintf("streams=%d", streams), func(b *testing.B) {
			b.ReportAllocs()
			clientSess, serverSess := newBenchSessions(b)

			var closing atomic.Bool
			var serverWg sync.WaitGroup
			serverWg.Add(1)
			go func() {
				defer serverWg.Done()
				var streamWg sync.WaitGroup
				defer streamWg.Wait()
				for {
					str, err := serverSess.AcceptStream()
					if err != nil {
						if !closing.Load() {
							b.Errorf("AcceptStream failed: %v", err)
						}
						return
					}
					streamWg.Add(1)
					go func(s muxado.Stream) {
						defer streamWg.Done()
						var one [1]byte
						_, err := s.Read(one[:])
						if err != nil && !errors.Is(err, io.EOF) && !closing.Load() {
							b.Errorf("server drain failed: %v", err)
						}
						_ = s.Close()
					}(str)
				}
			}()

			b.Cleanup(func() {
				closing.Store(true)
				_ = clientSess.Close()
				_ = serverSess.Close()
				serverWg.Wait()
			})

			if streams == 1 {
				var one [1]byte
				for b.Loop() {
					if b.Failed() {
						break
					}
					str, err := clientSess.OpenStream()
					if err != nil {
						b.Fatalf("OpenStream failed: %v", err)
					}
					if err := str.CloseWrite(); err != nil {
						b.Fatalf("CloseWrite failed: %v", err)
					}
					if _, err := str.Read(one[:]); err != nil && !errors.Is(err, io.EOF) {
						b.Fatalf("client drain failed: %v", err)
					}
					_ = str.Close()
				}
				return
			}

			for b.Loop() {
				if b.Failed() {
					break
				}
				var wg sync.WaitGroup
				wg.Add(streams)
				start := make(chan struct{})
				for range streams {
					go func() {
						defer wg.Done()
						<-start
						str, err := clientSess.OpenStream()
						if err != nil {
							b.Errorf("OpenStream failed: %v", err)
							return
						}
						if err := str.CloseWrite(); err != nil {
							b.Errorf("CloseWrite failed: %v", err)
							_ = str.Close()
							return
						}
						var one [1]byte
						if _, err := str.Read(one[:]); err != nil && !errors.Is(err, io.EOF) {
							b.Errorf("client drain failed: %v", err)
						}
						_ = str.Close()
					}()
				}
				close(start)
				wg.Wait()
			}
		})
	}
}

// BenchmarkTypedStreamOpenClose measures stream lifecycle overhead when using
// the TypedStreamSession wrapper (4-byte stream type prefix).
func BenchmarkTypedStreamOpenClose(b *testing.B) {
	const benchStreamType muxado.StreamType = 42

	for _, streams := range []int{1, 16} {
		b.Run(fmt.Sprintf("streams=%d", streams), func(b *testing.B) {
			b.ReportAllocs()
			clientRaw, serverRaw := newBenchSessions(b)
			clientSess := muxado.NewTypedStreamSession(clientRaw)
			serverSess := muxado.NewTypedStreamSession(serverRaw)

			var closing atomic.Bool
			var serverWg sync.WaitGroup
			serverWg.Add(1)
			go func() {
				defer serverWg.Done()
				var streamWg sync.WaitGroup
				defer streamWg.Wait()
				for {
					str, err := serverSess.AcceptTypedStream()
					if err != nil {
						if !closing.Load() {
							b.Errorf("AcceptTypedStream failed: %v", err)
						}
						return
					}
					if str.StreamType() != benchStreamType {
						b.Errorf("unexpected stream type: got %d, want %d", str.StreamType(), benchStreamType)
					}
					streamWg.Add(1)
					go func(s muxado.TypedStream) {
						defer streamWg.Done()
						var one [1]byte
						_, err := s.Read(one[:])
						if err != nil && !errors.Is(err, io.EOF) && !closing.Load() {
							b.Errorf("server drain failed: %v", err)
						}
						_ = s.Close()
					}(str)
				}
			}()

			b.Cleanup(func() {
				closing.Store(true)
				_ = clientSess.Close()
				_ = serverSess.Close()
				serverWg.Wait()
			})

			if streams == 1 {
				var one [1]byte
				for b.Loop() {
					if b.Failed() {
						break
					}
					str, err := clientSess.OpenTypedStream(benchStreamType)
					if err != nil {
						b.Fatalf("OpenTypedStream failed: %v", err)
					}
					if err := str.CloseWrite(); err != nil {
						b.Fatalf("CloseWrite failed: %v", err)
					}
					if _, err := str.Read(one[:]); err != nil && !errors.Is(err, io.EOF) {
						b.Fatalf("client drain failed: %v", err)
					}
					_ = str.Close()
				}
				return
			}

			for b.Loop() {
				if b.Failed() {
					break
				}
				var wg sync.WaitGroup
				wg.Add(streams)
				start := make(chan struct{})
				for range streams {
					go func() {
						defer wg.Done()
						<-start
						str, err := clientSess.OpenTypedStream(benchStreamType)
						if err != nil {
							b.Errorf("OpenTypedStream failed: %v", err)
							return
						}
						if err := str.CloseWrite(); err != nil {
							b.Errorf("CloseWrite failed: %v", err)
							_ = str.Close()
							return
						}
						var one [1]byte
						if _, err := str.Read(one[:]); err != nil && !errors.Is(err, io.EOF) {
							b.Errorf("client drain failed: %v", err)
						}
						_ = str.Close()
					}()
				}
				close(start)
				wg.Wait()
			}
		})
	}
}

func newBenchSessions(b *testing.B) (client, server muxado.Session) {
	b.Helper()
	clientConn, serverConn, err := tcpLoopbackPair()
	if err != nil {
		b.Fatalf("tcp loopback setup failed: %v", err)
	}
	clientCfg := &muxado.Config{
		MaxWindowSize: benchWindowSize,
		AcceptBacklog: benchAcceptBack,
	}
	serverCfg := &muxado.Config{
		MaxWindowSize: benchWindowSize,
		AcceptBacklog: benchAcceptBack,
	}
	return muxado.Client(clientConn, clientCfg), muxado.Server(serverConn, serverCfg)
}

func openPersistentStreams(b *testing.B, clientSess, serverSess muxado.Session, count int) ([]muxado.Stream, []muxado.Stream) {
	b.Helper()
	clientStreams := make([]muxado.Stream, count)
	serverStreams := make([]muxado.Stream, count)

	var one [1]byte
	for i := range count {
		cs, err := clientSess.OpenStream()
		if err != nil {
			b.Fatalf("OpenStream[%d] failed: %v", i, err)
		}
		if _, err := cs.Write(one[:]); err != nil {
			b.Fatalf("handshake write[%d] failed: %v", i, err)
		}
		ss, err := serverSess.AcceptStream()
		if err != nil {
			b.Fatalf("AcceptStream[%d] failed: %v", i, err)
		}
		if _, err := io.ReadFull(ss, one[:]); err != nil {
			b.Fatalf("handshake read[%d] failed: %v", i, err)
		}
		clientStreams[i] = cs
		serverStreams[i] = ss
	}
	return clientStreams, serverStreams
}

func tcpLoopbackPair() (net.Conn, net.Conn, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = l.Close() }()

	type acceptResult struct {
		conn net.Conn
		err  error
	}
	acceptCh := make(chan acceptResult, 1)
	go func() {
		conn, err := l.Accept()
		acceptCh <- acceptResult{conn: conn, err: err}
	}()

	clientConn, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		return nil, nil, err
	}

	res := <-acceptCh
	if res.err != nil {
		_ = clientConn.Close()
		return nil, nil, res.err
	}
	return clientConn, res.conn, nil
}

func serveEcho(b *testing.B, sess muxado.Session, expectedSize int64, closing *atomic.Bool) {
	var streamWg sync.WaitGroup
	defer streamWg.Wait()

	for {
		str, err := sess.AcceptStream()
		if err != nil {
			if closing.Load() {
				return
			}
			b.Errorf("AcceptStream failed: %v", err)
			return
		}

		streamWg.Add(1)
		go func(s muxado.Stream) {
			defer streamWg.Done()
			defer func() { _ = s.Close() }()

			if err := echoN(s, expectedSize); err != nil {
				if closing.Load() {
					return
				}
				b.Errorf("server echo failed: %v", err)
			}
		}(str)
	}
}

func writeN(w io.Writer, n int64, chunkSize int) error {
	for rem := n; rem > 0; {
		chunk := min(rem, int64(chunkSize))
		nw, err := w.Write(benchSourceBuf[:chunk])
		rem -= int64(nw)
		if err != nil {
			return err
		}
	}
	return nil
}

func discardN(r io.Reader, n int64) error {
	bp := benchBufPool.Get().(*[]byte)
	defer benchBufPool.Put(bp)
	return discardNWithBuf(r, n, *bp)
}

func discardNWithBuf(r io.Reader, n int64, buf []byte) error {
	for rem := n; rem > 0; {
		chunk := min(rem, int64(len(buf)))
		nr, err := r.Read(buf[:chunk])
		rem -= int64(nr)
		if err != nil {
			if rem == 0 && errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
	return nil
}

func echoN(rw io.ReadWriter, n int64) error {
	bp := benchBufPool.Get().(*[]byte)
	defer benchBufPool.Put(bp)
	return echoNWithBuf(rw, n, *bp)
}

func echoNWithBuf(rw io.ReadWriter, n int64, buf []byte) error {
	for rem := n; rem > 0; {
		chunk := min(rem, int64(len(buf)))
		nr, readErr := rw.Read(buf[:chunk])
		if nr > 0 {
			written := 0
			for written < nr {
				nw, writeErr := rw.Write(buf[written:nr])
				written += nw
				if writeErr != nil {
					return writeErr
				}
			}
			rem -= int64(nr)
		}
		if readErr != nil {
			if rem == 0 && errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
	}
	return nil
}
