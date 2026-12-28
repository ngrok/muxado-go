// WAN measurements: each version of muxado against itself and against the
// other, over TLS over real kernel TCP, in a network namespace whose loopback
// is shaped with netem. See wan.sh, which sets that up and runs TestWAN.
package interop

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	crand "crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// loCounters returns packets and bytes received on lo.
func loCounters(t *testing.T) (packets, bytes int64) {
	f, err := os.Open("/proc/net/dev")
	must(t, err)
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if after, ok := strings.CutPrefix(line, "lo:"); ok {
			_, err := fmt.Sscan(after, &bytes, &packets)
			must(t, err)
			return packets, bytes
		}
	}
	must(t, sc.Err())
	t.Fatal("no lo in /proc/net/dev")
	return 0, 0
}

var wanTLS = sync.OnceValues(func() (*tls.Config, *tls.Config) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), crand.Reader)
	if err != nil {
		panic(err)
	}
	tmpl := x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "wan"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, DNSNames: []string{"wan"}}
	der, err := x509.CreateCertificate(crand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		panic(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		panic(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &tls.Config{RootCAs: pool, ServerName: "wan"}, &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
})

func wanPair(t *testing.T, p pairing) (Sess, Sess) {
	c, s := transports[1].dial(t)
	cc, sc := wanTLS()
	tc, ts := tls.Client(c, cc), tls.Server(s, sc)
	errc := make(chan error, 1)
	go func() { errc <- ts.Handshake() }()
	if err := tc.Handshake(); err != nil {
		t.Fatal(err)
	}
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	// let the handshake's tail (session tickets, ACKs) drain
	time.Sleep(300 * time.Millisecond)
	return p.client.client(tc, 0, 0), p.server.server(ts, 0, 0)
}

type wanResult struct {
	Scenario string  `json:"scenario"`
	Pairing  string  `json:"pairing"`
	Ops      int     `json:"ops"`
	Seconds  float64 `json:"seconds"`
	P50ms    float64 `json:"p50_ms"`
	P99ms    float64 `json:"p99_ms"`
	Packets  int64   `json:"packets"`
	Bytes    int64   `json:"bytes"`
	Payload  int64   `json:"payload_bytes"`
}

type scenario struct {
	name string
	// run performs the workload and returns the number of ops, application
	// payload bytes carried, and per-op latencies if meaningful
	run func(t *testing.T, client, server Sess) (ops int, payload int64, lat []time.Duration)
}

// must fails the test on err and ends the calling goroutine. Unlike
// t.Fatal it is safe on goroutines other than the test's, where it only ends
// that goroutine (WaitGroup.Go's Done still runs).
func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Error(err)
		runtime.Goexit()
	}
}

var wanScenarios = []scenario{
	// One long-lived stream, sequential small request / response: an RPC or
	// keep-alive HTTP connection through the tunnel.
	{"rpc: 200B request, 2KB response, 1 stream", func(t *testing.T, client, server Sess) (int, int64, []time.Duration) {
		const n, req, resp = 100, 200, 2048
		go func() {
			str, err := server.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, resp)
			for {
				if _, err := io.ReadFull(str, buf[:req]); err != nil {
					return
				}
				if _, err := str.Write(buf); err != nil {
					return
				}
			}
		}()
		str, err := client.Open()
		must(t, err)
		buf := make([]byte, resp)
		var lat []time.Duration
		for range n {
			start := time.Now()
			_, err := str.Write(buf[:req])
			must(t, err)
			_, err = io.ReadFull(str, buf)
			must(t, err)
			lat = append(lat, time.Since(start))
		}
		return n, n * (req + resp), lat
	}},
	// A new stream per request, 16 at a time: HTTP requests proxied through
	// a tunnel, each on its own stream. The side that accepts the connection
	// opens the stream, as an ngrok edge does toward an agent.
	{"http-like: stream per request, 500B up, 8KB down, 16 concurrent", func(t *testing.T, client, server Sess) (int, int64, []time.Duration) {
		const n, par, req, resp = 480, 16, 500, 8192
		go func() {
			for {
				str, err := client.Accept()
				if err != nil {
					return
				}
				go func() {
					buf := make([]byte, resp)
					if _, err := io.ReadFull(str, buf[:req]); err == nil {
						_, _ = str.Write(buf)
					}
					_ = str.Close()
				}()
			}
		}()
		var mu sync.Mutex
		var lat []time.Duration
		var wg sync.WaitGroup
		for range par {
			wg.Go(func() {
				buf := make([]byte, resp)
				for range n / par {
					start := time.Now()
					str, err := server.Open()
					must(t, err)
					_, err = str.Write(buf[:req])
					must(t, err)
					_, err = io.ReadFull(str, buf)
					must(t, err)
					_ = str.Close()
					mu.Lock()
					lat = append(lat, time.Since(start))
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		return n, n * (req + resp), lat
	}},
	// Bulk transfer on one stream, io.Copy on both ends.
	{"bulk: 16MB on 1 stream", func(t *testing.T, client, server Sess) (int, int64, []time.Duration) {
		return wanBulk(t, client, server, 1, 16<<20, 32*1024, 0)
	}},
	{"bulk: 8 streams x 4MB", func(t *testing.T, client, server Sess) (int, int64, []time.Duration) {
		return wanBulk(t, client, server, 8, 4<<20, 32*1024, 0)
	}},
	// The receiving application is the bottleneck: it takes 16KB every 10ms
	// (1.6MB/s), so the stream runs on flow control the whole time.
	{"slow consumer: 4MB read at 1.6MB/s", func(t *testing.T, client, server Sess) (int, int64, []time.Duration) {
		return wanBulk(t, client, server, 1, 4<<20, 16*1024, 10*time.Millisecond)
	}},
	// The receiving application parses with small reads and no buffering.
	{"small reads: 2MB read 64 bytes at a time", func(t *testing.T, client, server Sess) (int, int64, []time.Duration) {
		return wanBulk(t, client, server, 1, 2<<20, 64, 0)
	}},
	// Many streams each carrying a trickle of small messages one way with
	// replies: chat, telemetry, websocket frames.
	{"chatty: 64 streams x 50 round trips of 100B", func(t *testing.T, client, server Sess) (int, int64, []time.Duration) {
		const streams, n, size = 64, 50, 100
		go echoServer(server, 4096)
		var mu sync.Mutex
		var lat []time.Duration
		var wg sync.WaitGroup
		for range streams {
			wg.Go(func() {
				str, err := client.Open()
				must(t, err)
				buf := make([]byte, size)
				for range n {
					start := time.Now()
					_, err := str.Write(buf)
					must(t, err)
					_, err = io.ReadFull(str, buf)
					must(t, err)
					mu.Lock()
					lat = append(lat, time.Since(start))
					mu.Unlock()
				}
				_ = str.Close()
			})
		}
		wg.Wait()
		return streams * n, streams * n * size * 2, lat
	}},
}

// wanBulk sends total bytes on each of streams streams from server to
// client. The client reads with a readSize buffer, pausing after each read.
func wanBulk(t *testing.T, client, server Sess, streams int, total int64, readSize int, pause time.Duration) (int, int64, []time.Duration) {
	go func() {
		for {
			str, err := server.Accept()
			if err != nil {
				return
			}
			go func() {
				// the client says hello, then gets the payload
				if _, err := io.ReadFull(str, make([]byte, 1)); err != nil {
					return
				}
				_, _ = io.CopyBuffer(onlyWriter{str}, io.LimitReader(zeros{}, total), make([]byte, 32*1024))
				_ = str.CloseWrite()
			}()
		}
	}()
	var wg sync.WaitGroup
	for range streams {
		wg.Go(func() {
			str, err := client.Open()
			must(t, err)
			_, err = str.Write([]byte{1})
			must(t, err)
			buf := make([]byte, readSize)
			var got int64
			for {
				n, err := str.Read(buf)
				got += int64(n)
				if err == io.EOF {
					break
				}
				must(t, err)
				if pause > 0 {
					time.Sleep(pause)
				}
			}
			if got != total {
				t.Errorf("received %d bytes, want %d", got, total)
			}
			_ = str.Close()
		})
	}
	wg.Wait()
	return streams, int64(streams) * total, nil
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestWAN(t *testing.T) {
	out := os.Getenv("WAN_OUT")
	if out == "" {
		t.Skip("set WAN_OUT (see wan.sh)")
	}
	pairs := []pairing{{oldImpl, oldImpl}, {curImpl, curImpl}, {oldImpl, curImpl}, {curImpl, oldImpl}}
	var results []wanResult
	for _, sc := range wanScenarios {
		for _, p := range pairs {
			// best of 3 by time, to shed TCP's own variance
			var best *wanResult
			for range 3 {
				client, server := wanPair(t, p)
				p0, b0 := loCounters(t)
				start := time.Now()
				ops, payload, lat := sc.run(t, client, server)
				elapsed := time.Since(start)
				time.Sleep(150 * time.Millisecond) // trailing ACKs and window updates
				p1, b1 := loCounters(t)
				_ = client.Close()
				_ = server.Close()
				time.Sleep(400 * time.Millisecond)
				if t.Failed() {
					// a failed run's payload count and time are wrong; save nothing
					t.FailNow()
				}
				r := wanResult{Scenario: sc.name, Pairing: p.client.name + "→" + p.server.name, Ops: ops, Seconds: elapsed.Seconds(), Packets: p1 - p0, Bytes: b1 - b0, Payload: payload}
				if len(lat) > 0 {
					slices.Sort(lat)
					r.P50ms = float64(lat[len(lat)/2]) / 1e6
					r.P99ms = float64(lat[len(lat)*99/100]) / 1e6
				}
				if best == nil || r.Seconds < best.Seconds {
					best = &r
				}
			}
			results = append(results, *best)
			t.Logf("%-62s %-8s %7.2fs p50=%7.1fms p99=%7.1fms packets=%7d bytes=%9d overhead=%5.1f%%", best.Scenario, best.Pairing, best.Seconds, best.P50ms, best.P99ms, best.Packets, best.Bytes, 100*float64(best.Bytes-best.Payload)/float64(best.Payload))
		}
	}
	data, _ := json.MarshalIndent(results, "", " ")
	if err := os.WriteFile(out, data, 0o644); err != nil {
		t.Fatal(err)
	}
}
