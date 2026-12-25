// Benchmarks for the hot paths that the performance work changes, and for the
// memory a server pays per idle session.
//
// The Stream* benchmarks in benchmark_test.go measure throughput and latency
// over plaintext TCP. These add what those can't show:
//
//	wire-writes/op  Write calls made on the raw transport (with TCP_NODELAY,
//	                Go's default, each is a syscall and usually a segment)
//	wire-B/op       bytes written to the raw transport, including TLS record
//	                overhead on the tls transport
//	reads/op        Read calls the sessions make on the transport they were
//	                given (on tls, the TLS connection)
//
// All three are summed over both endpoints. Echo, EchoDeadline, OneWay and
// OpenClose run over tcp and over tls, because TLS turns every transport
// write into a record. BenchmarkFootprint reports the heap and goroutines an
// idle session keeps.
//
// Sub-benchmark names follow benchstat's key=value convention. Run with:
//
//	go test -run '^$' -bench '^Benchmark(Echo|EchoDeadline|OneWay|OpenClose|ManySessions|SessionProxy)$' -benchmem -count 10 . > new.txt
//	go test -run '^$' -bench '^BenchmarkFootprint$' -benchtime 1x -count 5 .
//	benchstat old.txt new.txt

package muxado_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"math/big"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	muxado "golang.ngrok.com/muxado/v2"
)

// wireStats counts what the sessions read from and write to the transport.
type wireStats struct {
	writes atomic.Int64
	bytes  atomic.Int64
	reads  atomic.Int64
}

func (w *wireStats) reset() {
	w.writes.Store(0)
	w.bytes.Store(0)
	w.reads.Store(0)
}

func (w *wireStats) report(b *testing.B) {
	n := float64(b.N)
	b.ReportMetric(float64(w.writes.Load())/n, "wire-writes/op")
	b.ReportMetric(float64(w.bytes.Load())/n, "wire-B/op")
	b.ReportMetric(float64(w.reads.Load())/n, "reads/op")
}

// writeCountingConn counts writes. It sits underneath TLS, so it sees what
// would be handed to the kernel.
type writeCountingConn struct {
	net.Conn
	stats *wireStats
}

func (c *writeCountingConn) Write(p []byte) (int, error) {
	c.stats.writes.Add(1)
	c.stats.bytes.Add(int64(len(p)))
	return c.Conn.Write(p)
}

// readCountingConn counts the reads a session makes on its transport. It sits
// on top of TLS, so it sees the session's reads rather than the TLS layer's.
type readCountingConn struct {
	net.Conn
	stats *wireStats
}

func (c *readCountingConn) Read(p []byte) (int, error) {
	c.stats.reads.Add(1)
	return c.Conn.Read(p)
}

type benchTransport struct {
	name string
	dial func(tb testing.TB) (client, server net.Conn, stats *wireStats)
}

var benchTransports = []benchTransport{
	{"tcp", benchTCP},
	{"tls", benchTLS},
}

func benchTCP(tb testing.TB) (net.Conn, net.Conn, *wireStats) {
	tb.Helper()
	c, s, err := tcpLoopbackPair()
	if err != nil {
		tb.Fatal(err)
	}
	stats := new(wireStats)
	return &writeCountingConn{c, stats}, &writeCountingConn{s, stats}, stats
}

// benchTLSConfigs makes a self-signed P-256 certificate once per test binary,
// so that no benchmark spends its time on key generation.
var benchTLSConfigs = sync.OnceValues(func() (client, server *tls.Config) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	tmpl := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "muxado.bench"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"muxado.bench"},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		panic(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		panic(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	client = &tls.Config{RootCAs: roots, ServerName: "muxado.bench"}
	server = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	return client, server
})

func benchTLS(tb testing.TB) (net.Conn, net.Conn, *wireStats) {
	tb.Helper()
	clientConf, serverConf := benchTLSConfigs()
	c, s, stats := benchTCP(tb)
	tc, ts := tls.Client(c, clientConf), tls.Server(s, serverConf)
	errc := make(chan error, 1)
	go func() { errc <- ts.Handshake() }()
	if err := tc.Handshake(); err != nil {
		tb.Fatal(err)
	}
	if err := <-errc; err != nil {
		tb.Fatal(err)
	}
	return tc, ts, stats
}

// benchPair returns a client and server session over tr with the default
// Config, closed when the benchmark ends.
func benchPair(tb testing.TB, tr benchTransport) (client, server muxado.Session, stats *wireStats) {
	tb.Helper()
	c, s, stats := tr.dial(tb)
	c, s = &readCountingConn{c, stats}, &readCountingConn{s, stats}
	client, server = muxado.Client(c, nil), muxado.Server(s, nil)
	tb.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	return client, server, stats
}

// serveFixedEcho accepts streams until the session ends and echoes size-byte
// messages on each of them.
func serveFixedEcho(sess muxado.Session, size int) {
	for {
		str, err := sess.AcceptStream()
		if err != nil {
			return
		}
		go func() {
			defer func() { _ = str.Close() }()
			buf := make([]byte, size)
			for {
				if _, err := io.ReadFull(str, buf); err != nil {
					return
				}
				if _, err := str.Write(buf); err != nil {
					return
				}
			}
		}()
	}
}

// benchEcho measures round trips of size-byte messages on long-lived streams.
// One op is one round trip on one stream: the shape of RPC and of small HTTP
// exchanges through a tunnel.
func benchEcho(b *testing.B, tr benchTransport, size, streams int, deadline bool) {
	client, server, stats := benchPair(b, tr)
	go serveFixedEcho(server, size)

	strs := make([]muxado.Stream, streams)
	for i := range strs {
		str, err := client.OpenStream()
		if err != nil {
			b.Fatal(err)
		}
		if deadline {
			// a far-off deadline: it never fires, but the write path has to
			// arm a timeout for every frame
			if err := str.SetDeadline(time.Now().Add(time.Hour)); err != nil {
				b.Fatal(err)
			}
		}
		// warm up: creates the stream on the remote and sizes the buffers
		buf := make([]byte, size)
		if _, err := str.Write(buf); err != nil {
			b.Fatal(err)
		}
		if _, err := io.ReadFull(str, buf); err != nil {
			b.Fatal(err)
		}
		strs[i] = str
	}

	var remaining atomic.Int64
	remaining.Store(int64(b.N))
	var wg sync.WaitGroup
	b.SetBytes(int64(size))
	b.ReportAllocs()
	stats.reset()
	b.ResetTimer()
	for _, str := range strs {
		wg.Go(func() {
			buf := make([]byte, size)
			for remaining.Add(-1) >= 0 {
				if _, err := str.Write(buf); err != nil {
					b.Error(err)
					return
				}
				if _, err := io.ReadFull(str, buf); err != nil {
					b.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	b.StopTimer()
	stats.report(b)
}

func BenchmarkEcho(b *testing.B) {
	for _, tr := range benchTransports {
		for _, size := range []int{64, 1024, 16 * 1024} {
			for _, streams := range []int{1, 64} {
				b.Run(fmt.Sprintf("transport=%s/size=%d/streams=%d", tr.name, size, streams), func(b *testing.B) {
					benchEcho(b, tr, size, streams, false)
				})
			}
		}
	}
}

// BenchmarkEchoDeadline is BenchmarkEcho with a deadline set on each stream,
// as net/http and most proxies do.
func BenchmarkEchoDeadline(b *testing.B) {
	for _, tr := range benchTransports {
		b.Run("transport="+tr.name+"/size=1024/streams=1", func(b *testing.B) {
			benchEcho(b, tr, 1024, 1, true)
		})
	}
}

// benchOneWay measures a one-way transfer: the client writes chunk-byte
// messages and the server reads them into a readBuf-byte buffer. One op is
// one chunk written. The timer stops once the server has read everything.
func benchOneWay(b *testing.B, tr benchTransport, chunk, readBuf, streams int) {
	client, server, stats := benchPair(b, tr)

	var received sync.WaitGroup
	received.Add(streams)
	go func() {
		for {
			str, err := server.AcceptStream()
			if err != nil {
				return
			}
			go func() {
				defer received.Done()
				defer func() { _ = str.Close() }()
				buf := make([]byte, readBuf)
				for {
					if _, err := str.Read(buf); err != nil {
						return
					}
				}
			}()
		}
	}()

	strs := make([]muxado.Stream, streams)
	for i := range strs {
		str, err := client.OpenStream()
		if err != nil {
			b.Fatal(err)
		}
		// the first write creates the stream on the server
		if _, err := str.Write(make([]byte, chunk)); err != nil {
			b.Fatal(err)
		}
		strs[i] = str
	}

	var remaining atomic.Int64
	remaining.Store(int64(b.N))
	var wg sync.WaitGroup
	b.SetBytes(int64(chunk))
	b.ReportAllocs()
	stats.reset()
	b.ResetTimer()
	for _, str := range strs {
		wg.Go(func() {
			// half-close, so that the reader sees EOF once it has read it
			// all, also when a write fails
			defer func() {
				if err := str.CloseWrite(); err != nil {
					b.Error(err)
				}
			}()
			buf := make([]byte, chunk)
			for remaining.Add(-1) >= 0 {
				if _, err := str.Write(buf); err != nil {
					b.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	received.Wait()
	b.StopTimer()
	stats.report(b)
}

func BenchmarkOneWay(b *testing.B) {
	cases := []struct {
		name           string
		chunk, readBuf int
		streams        int
	}{
		// bulk transfer the way io.Copy does it
		{"shape=bulk32K/streams=1", 32 * 1024, 32 * 1024, 1},
		{"shape=bulk32K/streams=8", 32 * 1024, 32 * 1024, 8},
		// a stream of small messages, e.g. log lines or websocket frames
		{"shape=msg256/streams=1", 256, 4096, 1},
		{"shape=msg256/streams=64", 256, 4096, 64},
		// a consumer parsing with tiny reads and no bufio
		{"shape=msg4K-read64/streams=1", 4096, 64, 1},
	}
	for _, tr := range benchTransports {
		for _, c := range cases {
			b.Run("transport="+tr.name+"/"+c.name, func(b *testing.B) {
				benchOneWay(b, tr, c.chunk, c.readBuf, c.streams)
			})
		}
	}
}

// BenchmarkOpenClose measures the whole life of a short stream: open, send a
// small request, read a small response, close. This is one proxied
// connection through a tunnel. One op is one stream.
func BenchmarkOpenClose(b *testing.B) {
	const reqSize, respSize = 128, 512
	for _, tr := range benchTransports {
		for _, par := range []int{1, 16} {
			b.Run(fmt.Sprintf("transport=%s/parallel=%d", tr.name, par), func(b *testing.B) {
				client, server, stats := benchPair(b, tr)
				go func() {
					for {
						str, err := server.AcceptStream()
						if err != nil {
							return
						}
						go func() {
							buf := make([]byte, respSize)
							if _, err := io.ReadFull(str, buf[:reqSize]); err == nil {
								_, _ = str.Write(buf)
							}
							_ = str.Close()
						}()
					}
				}()

				var remaining atomic.Int64
				remaining.Store(int64(b.N))
				var wg sync.WaitGroup
				b.ReportAllocs()
				stats.reset()
				b.ResetTimer()
				for range par {
					wg.Go(func() {
						buf := make([]byte, respSize)
						for remaining.Add(-1) >= 0 {
							str, err := client.OpenStream()
							if err != nil {
								b.Error(err)
								return
							}
							if _, err := str.Write(buf[:reqSize]); err != nil {
								b.Error(err)
								return
							}
							if _, err := io.ReadFull(str, buf); err != nil {
								b.Error(err)
								return
							}
							_ = str.Close()
						}
					})
				}
				wg.Wait()
				b.StopTimer()
				stats.report(b)
			})
		}
	}
}

// BenchmarkManySessions runs 64-byte round trips over many sessions at once,
// one stream each, the way a server process does. It shows contention on
// state that sessions share. One op is one round trip.
func BenchmarkManySessions(b *testing.B) {
	const size = 64
	for _, sessions := range []int{1, 64} {
		b.Run(fmt.Sprintf("transport=tcp/sessions=%d", sessions), func(b *testing.B) {
			strs := make([]muxado.Stream, sessions)
			for i := range strs {
				client, server, _ := benchPair(b, benchTransports[0])
				go serveFixedEcho(server, size)
				str, err := client.OpenStream()
				if err != nil {
					b.Fatal(err)
				}
				// warm up: creates the stream on the remote
				buf := make([]byte, size)
				if _, err := str.Write(buf); err != nil {
					b.Fatal(err)
				}
				if _, err := io.ReadFull(str, buf); err != nil {
					b.Fatal(err)
				}
				strs[i] = str
			}
			var remaining atomic.Int64
			remaining.Store(int64(b.N))
			var wg sync.WaitGroup
			b.SetBytes(size)
			b.ReportAllocs()
			b.ResetTimer()
			for _, str := range strs {
				wg.Go(func() {
					buf := make([]byte, size)
					for remaining.Add(-1) >= 0 {
						if _, err := str.Write(buf); err != nil {
							b.Error(err)
							return
						}
						if _, err := io.ReadFull(str, buf); err != nil {
							b.Error(err)
							return
						}
					}
				})
			}
			wg.Wait()
		})
	}
}

// BenchmarkSessionProxy measures bulk writes on one stream whose remote end
// relays it to a TCP connection with io.Copy, as a proxy does. Reading into
// io.Discard instead would flatter changes to how a stream is read, because
// io.Discard reads in 8 KB chunks and drops the data. One op is one Write of
// size bytes.
func BenchmarkSessionProxy(b *testing.B) {
	for _, size := range []int{1 << 10, 16 << 10, 256 << 10} {
		b.Run(fmt.Sprintf("transport=tcp/size=%d", size), func(b *testing.B) {
			client, server, stats := benchPair(b, benchTransports[0])

			// the proxy's destination: a TCP connection drained by a sink
			dst, sink, err := tcpLoopbackPair()
			if err != nil {
				b.Fatal(err)
			}
			sunk := make(chan int64, 1)
			go func() {
				n, _ := io.Copy(io.Discard, sink)
				_ = sink.Close()
				sunk <- n
			}()
			go func() {
				str, err := server.AcceptStream()
				if err != nil {
					_ = dst.Close()
					return
				}
				_, _ = io.Copy(dst, str)
				_ = dst.Close()
				_ = str.Close()
			}()

			str, err := client.OpenStream()
			if err != nil {
				b.Fatal(err)
			}
			buf := make([]byte, size)

			b.SetBytes(int64(size))
			b.ReportAllocs()
			stats.reset()
			var total int64
			for b.Loop() {
				n, err := str.Write(buf)
				if err != nil {
					b.Fatal(err)
				}
				total += int64(n)
			}
			if err := str.CloseWrite(); err != nil {
				b.Fatal(err)
			}
			if got := <-sunk; got != total {
				b.Fatalf("sink read %d bytes, want %d", got, total)
			}
			stats.report(b)
			_ = str.Close()
		})
	}
}

// heapInUse returns the live heap after a full GC.
func heapInUse() int64 {
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return int64(ms.HeapAlloc)
}

// BenchmarkFootprint measures what idle sessions and streams keep in memory,
// which bounds how many agents one server can hold.
//
// It is not a timing benchmark. Each iteration builds 2000 session pairs over
// net.Pipe, so no socket or TLS state is counted, and reports the live heap
// growth per endpoint (heap-B/endpoint; an endpoint is one end of a session)
// and the goroutines per endpoint. Goroutine stacks are not in the heap
// figure: budget at least 2 KB more per goroutine. The net.Pipe-only variant
// is the harness's own share (the pipes and the bookkeeping), to subtract
// from the others for an absolute figure; differences between versions need
// no correction. The heartbeat variants include one goroutine per endpoint
// that belongs to the harness, parked in an accept as a server's would be.
// Run it with -benchtime 1x; ns/op is meaningless.
func BenchmarkFootprint(b *testing.B) {
	const (
		sessions = 2000
		reqSize  = 512  // request sent on each stream
		respSize = 2048 // response sent back on each stream
	)

	variants := []struct {
		name      string
		bare      bool // net.Pipe only, no sessions
		streams   int
		heartbeat bool
	}{
		{name: "net.Pipe-only", bare: true},
		{name: "idle-session"},
		{name: "idle-session+heartbeat", heartbeat: true},
		{name: "session+10-idle-streams", streams: 10},
		{name: "session+10-idle-streams+heartbeat", streams: 10, heartbeat: true},
	}

	// A heartbeat's sender only notices Close on its next beat, so the
	// default 10s interval would make every iteration wait that long for the
	// goroutines to exit. The interval doesn't change what a session keeps.
	hbConfig := muxado.NewHeartbeatConfig()
	hbConfig.Interval = time.Second

	for _, v := range variants {
		b.Run(v.name, func(b *testing.B) {
			for b.Loop() {
				// sized up front, so that growing them is not measured
				keep := make([]any, 0, 2*sessions*(3+2*v.streams))
				closers := make([]io.Closer, 0, 2*sessions)
				goBefore := runtime.NumGoroutine()
				heapBefore := heapInUse()

				for range sessions {
					cc, sc := net.Pipe()
					if v.bare {
						keep = append(keep, cc, sc)
						closers = append(closers, cc, sc)
						continue
					}
					client, server := muxado.Client(cc, nil), muxado.Server(sc, nil)
					keep = append(keep, client, server)

					open := client.OpenStream
					accept := server.AcceptStream
					var beats []*muxado.Heartbeat
					if v.heartbeat {
						hbc := muxado.NewHeartbeat(muxado.NewTypedStreamSession(client), func(time.Duration, bool) {}, hbConfig)
						hbs := muxado.NewHeartbeat(muxado.NewTypedStreamSession(server), func(time.Duration, bool) {}, hbConfig)
						keep = append(keep, hbc, hbs)
						// closing the session alone leaves a heartbeat
						// goroutine waiting for ever, so close the heartbeats
						closers = append(closers, hbc, hbs)
						// AcceptTypedStream is what answers the remote's
						// heartbeats, so both ends have to sit in it
						go func() { _, _ = hbc.AcceptTypedStream() }()
						accept = func() (muxado.Stream, error) { return hbs.AcceptTypedStream() }
						hbc.Start()
						hbs.Start()
						beats = []*muxado.Heartbeat{hbc, hbs}
						// with heartbeats on, application streams are typed,
						// as they are for every real heartbeat user
						open = func() (muxado.Stream, error) { return hbc.OpenTypedStream(1) }
					} else {
						closers = append(closers, client, server)
					}

					buf := make([]byte, respSize)
					for range v.streams {
						str, err := open()
						if err != nil {
							b.Fatal(err)
						}
						if _, err := str.Write(buf[:reqSize]); err != nil {
							b.Fatal(err)
						}
						remote, err := accept()
						if err != nil {
							b.Fatal(err)
						}
						if _, err := io.ReadFull(remote, buf[:reqSize]); err != nil {
							b.Fatal(err)
						}
						if _, err := remote.Write(buf); err != nil {
							b.Fatal(err)
						}
						if _, err := io.ReadFull(str, buf); err != nil {
							b.Fatal(err)
						}
						keep = append(keep, str, remote)
					}
					if v.heartbeat {
						// park the server in accept, as a server would be,
						// and check that heartbeats flow both ways
						go func() { _, _ = accept() }()
						for _, hb := range beats {
							if _, ok := hb.Beat(); !ok {
								b.Fatal("heartbeat failed")
							}
						}
					}
				}

				heapAfter := heapInUse()
				goAfter := runtime.NumGoroutine()
				endpoints := float64(2 * sessions)
				b.ReportMetric(float64(heapAfter-heapBefore)/endpoints, "heap-B/endpoint")
				b.ReportMetric(float64(goAfter-goBefore)/endpoints, "goroutines/endpoint")
				runtime.KeepAlive(keep)
				for _, c := range closers {
					_ = c.Close()
				}
				// let this population's goroutines exit, so that they are not
				// counted in the next measurement
				deadline := time.Now().Add(10 * time.Second)
				for runtime.NumGoroutine() > goBefore {
					if time.Now().After(deadline) {
						b.Fatalf("%d goroutines still running 10s after closing the sessions", runtime.NumGoroutine()-goBefore)
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
		})
	}
}
