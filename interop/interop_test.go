// Package interop checks that the working tree and an earlier version of
// muxado work together, whichever of them is the client and whichever the
// server.
//
// The earlier version ("old") is exported from git by run.sh into ./old under
// another module path, so that both can be linked into one test binary. Each
// test runs for all four pairings: old client with new server, new client
// with old server, and each version with itself. The old/old pairing is the
// control, and where behaviour is compared it is what defines "expected".
package interop

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"math/rand"
	"net"
	"sync"
	"testing"
	"time"

	old "example.com/muxadoold"
	cur "golang.ngrok.com/muxado/v2"
)

type Str interface {
	io.ReadWriteCloser
	CloseWrite() error
	Id() uint32
}

type Sess interface {
	Open() (Str, error)
	Accept() (Str, error)
	Close() error
	Wait() (error, error, []byte)
	Code(error) uint32
	// heartbeat-capable typed session over the same session
	Heartbeat(cb func(time.Duration, bool)) HB
}

type HB interface {
	Start()
	Beat() (time.Duration, bool)
	AcceptApp() (Str, uint32, error) // returns app (non-heartbeat) streams and their type
	OpenTyped(uint32) (Str, error)
}

// ---- adapters ----

type oldSess struct{ old.Session }

func (s oldSess) Open() (Str, error)   { return s.OpenStream() }
func (s oldSess) Accept() (Str, error) { return s.AcceptStream() }
func (s oldSess) Code(err error) uint32 {
	c, _ := old.GetError(err)
	return uint32(c)
}
func (s oldSess) Heartbeat(cb func(time.Duration, bool)) HB {
	return oldHB{old.NewHeartbeat(old.NewTypedStreamSession(s.Session), cb, &old.HeartbeatConfig{Interval: 20 * time.Millisecond, Tolerance: 5 * time.Second, Type: 0xFFFFFFFF})}
}

type oldHB struct{ *old.Heartbeat }

func (h oldHB) AcceptApp() (Str, uint32, error) {
	s, err := h.AcceptTypedStream()
	if err != nil {
		return nil, 0, err
	}
	return s, uint32(s.StreamType()), nil
}
func (h oldHB) OpenTyped(t uint32) (Str, error) {
	return h.OpenTypedStream(old.StreamType(t))
}

type curSess struct{ cur.Session }

func (s curSess) Open() (Str, error)   { return s.OpenStream() }
func (s curSess) Accept() (Str, error) { return s.AcceptStream() }
func (s curSess) Code(err error) uint32 {
	c, _ := cur.GetError(err)
	return uint32(c)
}
func (s curSess) Heartbeat(cb func(time.Duration, bool)) HB {
	return curHB{cur.NewHeartbeat(cur.NewTypedStreamSession(s.Session), cb, &cur.HeartbeatConfig{Interval: 20 * time.Millisecond, Tolerance: 5 * time.Second, Type: 0xFFFFFFFF})}
}

type curHB struct{ *cur.Heartbeat }

func (h curHB) AcceptApp() (Str, uint32, error) {
	s, err := h.AcceptTypedStream()
	if err != nil {
		return nil, 0, err
	}
	return s, uint32(s.StreamType()), nil
}
func (h curHB) OpenTyped(t uint32) (Str, error) {
	return h.OpenTypedStream(cur.StreamType(t))
}

type impl struct {
	name   string
	client func(io.ReadWriteCloser, uint32, uint32) Sess
	server func(io.ReadWriteCloser, uint32, uint32) Sess
}

var oldImpl = impl{
	"old",
	func(c io.ReadWriteCloser, w, b uint32) Sess {
		return oldSess{old.Client(c, &old.Config{MaxWindowSize: w, AcceptBacklog: b})}
	},
	func(c io.ReadWriteCloser, w, b uint32) Sess {
		return oldSess{old.Server(c, &old.Config{MaxWindowSize: w, AcceptBacklog: b})}
	},
}

var curImpl = impl{
	"new",
	func(c io.ReadWriteCloser, w, b uint32) Sess {
		return curSess{cur.Client(c, &cur.Config{MaxWindowSize: w, AcceptBacklog: b})}
	},
	func(c io.ReadWriteCloser, w, b uint32) Sess {
		return curSess{cur.Server(c, &cur.Config{MaxWindowSize: w, AcceptBacklog: b})}
	},
}

type pairing struct{ client, server impl }

var pairings = []pairing{
	{oldImpl, curImpl},
	{curImpl, oldImpl},
	{curImpl, curImpl},
	{oldImpl, oldImpl}, // control: what the released version does with itself
}

func (p pairing) String() string { return p.client.name + "-client_" + p.server.name + "-server" }

type transport struct {
	name string
	dial func(t testing.TB) (net.Conn, net.Conn)
}

var transports = []transport{
	{"pipe", func(testing.TB) (net.Conn, net.Conn) { return net.Pipe() }},
	{"tcp", func(t testing.TB) (net.Conn, net.Conn) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = l.Close() }()
		ch := make(chan net.Conn, 1)
		go func() {
			c, _ := l.Accept()
			ch <- c
		}()
		c, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		s := <-ch
		if s == nil {
			t.Fatal("accept failed")
		}
		return c, s
	}},
}

func forAll(t *testing.T, f func(t *testing.T, p pairing, tr transport)) {
	for _, p := range pairings {
		for _, tr := range transports {
			t.Run(p.String()+"/"+tr.name, func(t *testing.T) {
				t.Parallel()
				f(t, p, tr)
			})
		}
	}
}

func setup(t *testing.T, p pairing, tr transport, cw, sw uint32) (Sess, Sess) {
	c, s := tr.dial(t)
	return p.client.client(c, cw, 0), p.server.server(s, sw, 0)
}

func within(t *testing.T, d time.Duration, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not finish within %v", what, d)
	}
}

type onlyReader struct{ io.Reader }
type onlyWriter struct{ io.Writer }

// echoServer echoes every stream it accepts using reads of readSize.
func echoServer(s Sess, readSize int) {
	for {
		str, err := s.Accept()
		if err != nil {
			return
		}
		go func() {
			_, _ = io.CopyBuffer(onlyWriter{str}, onlyReader{str}, make([]byte, readSize))
			_ = str.Close()
		}()
	}
}

// roundTrip writes payload in writes of writeSize while reading the echo back
// in reads of readSize, half-closes, and checks the echo is intact.
func roundTrip(str Str, payload []byte, writeSize, readSize int) error {
	errc := make(chan error, 1)
	go func() {
		for off := 0; off < len(payload); off += writeSize {
			end := min(off+writeSize, len(payload))
			if _, err := str.Write(payload[off:end]); err != nil {
				errc <- fmt.Errorf("write at %d: %w", off, err)
				return
			}
		}
		errc <- str.CloseWrite()
	}()
	h := sha256.New()
	n, err := io.CopyBuffer(h, onlyReader{str}, make([]byte, readSize))
	if err != nil {
		return fmt.Errorf("read after %d bytes: %w", n, err)
	}
	if err := <-errc; err != nil {
		return err
	}
	if want := sha256.Sum256(payload); n != int64(len(payload)) || !bytes.Equal(h.Sum(nil), want[:]) {
		return fmt.Errorf("echo mismatch: got %d bytes, want %d", n, len(payload))
	}
	return str.Close()
}

// Many concurrent streams in both directions with payloads from empty to
// several windows, with write and read sizes picked at random per stream.
func TestEcho(t *testing.T) {
	forAll(t, func(t *testing.T, p pairing, tr transport) {
		client, server := setup(t, p, tr, 0, 0)
		defer func() { _ = client.Close() }()
		defer func() { _ = server.Close() }()
		go echoServer(server, 32*1024)
		go echoServer(client, 100)

		sizes := []int{0, 1, 4, 255, 4096, 65536, 262144, 262145, 1 << 20}
		ioSizes := []int{1, 13, 1000, 16 * 1024, 100 * 1024, 1 << 20}
		var wg sync.WaitGroup
		errs := make(chan error, 1000)
		for i, opener := range []Sess{client, server} {
			for j, size := range sizes {
				for k := range 4 {
					wg.Go(func() {
						rng := rand.New(rand.NewSource(int64(i*1000 + j*10 + k)))
						payload := make([]byte, size)
						rng.Read(payload)
						ws, rs := ioSizes[rng.Intn(len(ioSizes))], ioSizes[rng.Intn(len(ioSizes))]
						if size > 65536 && ws < 13 {
							ws = 1000
						}
						if size > 65536 && rs < 13 {
							rs = 13
						}
						str, err := opener.Open()
						if err != nil {
							errs <- err
							return
						}
						if err := roundTrip(str, payload, ws, rs); err != nil {
							errs <- fmt.Errorf("opener %d size %d write %d read %d: %w", i, size, ws, rs, err)
						}
					})
				}
			}
		}
		within(t, 120*time.Second, "echo", wg.Wait)
		close(errs)
		for err := range errs {
			t.Error(err)
		}
	})
}

// The two ends configured with different windows: the sender's must not be
// larger than the receiver's, but can be much smaller.
func TestMismatchedWindows(t *testing.T) {
	forAll(t, func(t *testing.T, p pairing, tr transport) {
		for _, w := range [][2]uint32{{1000, 0x40000}, {0x40000, 1000}, {64, 64}, {4096, 1 << 20}} {
			// one-way data only flows from the side with the smaller window
			client, server := setup(t, p, tr, w[0], w[1])
			sender, receiver := client, server
			if w[0] > w[1] {
				sender, receiver = server, client
			}
			payload := make([]byte, 300000)
			rand.New(rand.NewSource(1)).Read(payload)
			for _, readSize := range []int{3, 500, 70000} {
				errc := make(chan error, 2)
				go func() {
					str, err := sender.Open()
					if err != nil {
						errc <- err
						return
					}
					if _, err := str.Write(payload); err != nil {
						errc <- err
						return
					}
					errc <- str.CloseWrite()
				}()
				go func() {
					str, err := receiver.Accept()
					if err != nil {
						errc <- err
						return
					}
					h := sha256.New()
					n, err := io.CopyBuffer(h, onlyReader{str}, make([]byte, readSize))
					want := sha256.Sum256(payload)
					if err == nil && (n != int64(len(payload)) || !bytes.Equal(h.Sum(nil), want[:])) {
						err = fmt.Errorf("got %d bytes, corrupted or short", n)
					}
					_ = str.Close()
					errc <- err
				}()
				within(t, 60*time.Second, fmt.Sprintf("windows %v read %d", w, readSize), func() {
					for range 2 {
						if err := <-errc; err != nil {
							t.Errorf("windows %v read %d: %v", w, readSize, err)
						}
					}
				})
			}
			_ = client.Close()
			_ = server.Close()
		}
	})
}

// Heartbeats and typed streams, each side running its own implementation.
func TestHeartbeat(t *testing.T) {
	forAll(t, func(t *testing.T, p pairing, tr transport) {
		client, server := setup(t, p, tr, 0, 0)
		defer func() { _ = client.Close() }()
		defer func() { _ = server.Close() }()
		var mu sync.Mutex
		beats := map[string]int{}
		timeouts := 0
		cb := func(who string) func(time.Duration, bool) {
			return func(_ time.Duration, timeout bool) {
				mu.Lock()
				defer mu.Unlock()
				if timeout {
					timeouts++
				} else {
					beats[who]++
				}
			}
		}
		hc, hs := client.Heartbeat(cb("client")), server.Heartbeat(cb("server"))
		// app streams, typed
		go func() {
			for {
				str, typ, err := hs.AcceptApp()
				if err != nil {
					return
				}
				go func() {
					_, _ = fmt.Fprintf(str, "type=%d", typ)
					_ = str.Close()
				}()
			}
		}()
		go func() {
			for {
				if _, _, err := hc.AcceptApp(); err != nil {
					return
				}
			}
		}()
		hc.Start()
		hs.Start()
		within(t, 30*time.Second, "heartbeats", func() {
			for i := range 20 {
				if _, ok := hc.Beat(); !ok {
					t.Error("client Beat failed")
				}
				if _, ok := hs.Beat(); !ok {
					t.Error("server Beat failed")
				}
				str, err := hc.OpenTyped(uint32(i + 7))
				if err != nil {
					t.Error(err)
					return
				}
				got, err := io.ReadAll(str)
				if want := fmt.Sprintf("type=%d", i+7); err != nil || string(got) != want {
					t.Errorf("typed stream: got %q, %v; want %q", got, err, want)
				}
				_ = str.Close()
			}
			time.Sleep(200 * time.Millisecond)
		})
		mu.Lock()
		defer mu.Unlock()
		if timeouts != 0 || beats["client"] < 3 || beats["server"] < 3 {
			t.Errorf("timeouts=%d beats=%v", timeouts, beats)
		}
	})
}

// What each side sees when the other closes a stream or the session must not
// depend on which implementation the other side runs. The old/old pairing
// defines what is expected.
func TestCloseSemantics(t *testing.T) {
	type outcome struct {
		writeAfterPeerClose   uint32 // error code of a write to a stream the peer closed
		readAfterPeerClose    string
		clientWait            [2]uint32 // local, remote error codes from Wait
		serverWait            [2]uint32
		openAfterSessionClose uint32
		readOnDeadSession     uint32
	}
	run := func(t *testing.T, p pairing, tr transport) outcome {
		var o outcome
		client, server := setup(t, p, tr, 0, 0)
		str, err := client.Open()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := str.Write([]byte("hello")); err != nil {
			t.Fatal(err)
		}
		sstr, err := server.Accept()
		if err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 5)
		if _, err := io.ReadFull(sstr, buf); err != nil {
			t.Fatal(err)
		}
		// server closes; client reads EOF
		_ = sstr.Close()
		_, err = str.Read(buf)
		o.readAfterPeerClose = fmt.Sprint(err)
		// client keeps writing: the first is accepted, then the RST lands
		_, _ = str.Write([]byte("late"))
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if _, err = str.Write([]byte("late")); err != nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		o.writeAfterPeerClose = client.Code(err)

		// a second stream that is mid-read when the session is closed
		str2, err := client.Open()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := str2.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		if _, err := server.Accept(); err != nil {
			t.Fatal(err)
		}
		readErr := make(chan error, 1)
		go func() {
			_, err := str2.Read(make([]byte, 10))
			readErr <- err
		}()
		time.Sleep(20 * time.Millisecond)
		_ = server.Close()
		within(t, 10*time.Second, "session shutdown", func() {
			l, r, _ := server.Wait()
			o.serverWait = [2]uint32{server.Code(l), server.Code(r)}
			l, r, _ = client.Wait()
			o.clientWait = [2]uint32{client.Code(l), client.Code(r)}
			o.readOnDeadSession = client.Code(<-readErr)
		})
		_, err = client.Open()
		o.openAfterSessionClose = client.Code(err)
		_ = client.Close()
		return o
	}

	for _, tr := range transports {
		t.Run(tr.name, func(t *testing.T) {
			// the control has to be deterministic itself, or comparing
			// against one sample of it means nothing
			want := run(t, pairing{oldImpl, oldImpl}, tr)
			t.Logf("old/old: %+v", want)
			for range 4 {
				if got := run(t, pairing{oldImpl, oldImpl}, tr); got != want {
					t.Fatalf("old/old is not deterministic: %+v, then %+v", want, got)
				}
			}
			for _, p := range []pairing{{oldImpl, curImpl}, {curImpl, oldImpl}, {curImpl, curImpl}} {
				for range 5 {
					if got := run(t, p, tr); got != want {
						t.Errorf("%v: %+v, want %+v", p, got, want)
					}
				}
			}
		})
	}
}

// More streams than the accept backlog: the excess is refused, the rest work.
func TestAcceptBacklog(t *testing.T) {
	forAll(t, func(t *testing.T, p pairing, tr transport) {
		c, s := tr.dial(t)
		client, server := p.client.client(c, 0, 0), p.server.server(s, 0, 4)
		defer func() { _ = client.Close() }()
		defer func() { _ = server.Close() }()
		var strs []Str
		for i := range 12 {
			str, err := client.Open()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := str.Write([]byte{byte(i)}); err != nil {
				t.Fatal(err)
			}
			strs = append(strs, str)
		}
		// nothing has been accepted, so streams 4-11 find the queue full
		for i, str := range strs[4:] {
			_, err := readWithin(t, str, 2, 10*time.Second)
			if code := client.Code(err); code != uint32(cur.AcceptQueueFull) {
				t.Errorf("stream %d beyond the backlog: got %v (code %d), want accept queue full", i+4, err, code)
			}
		}
		for i := range 4 {
			type accepted struct {
				str Str
				err error
			}
			ch := make(chan accepted, 1)
			go func() {
				str, err := server.Accept()
				ch <- accepted{str, err}
			}()
			var a accepted
			select {
			case a = <-ch:
			case <-time.After(10 * time.Second):
				t.Fatal("accept did not return within 10s")
			}
			if a.err != nil {
				t.Fatal(a.err)
			}
			b, err := readWithin(t, a.str, 1, 10*time.Second)
			if err != nil || int(b[0]) != i {
				t.Fatalf("accepted stream %d carried %v, %v", i, b, err)
			}
			if _, err := a.str.Write([]byte("ok")); err != nil {
				t.Fatal(err)
			}
		}
		for i, str := range strs[:4] {
			if b, err := readWithin(t, str, 2, 10*time.Second); err != nil || string(b) != "ok" {
				t.Errorf("stream %d within the backlog: %q, %v", i, b, err)
			}
		}
	})
}

// readWithin reads exactly n bytes from str, failing the test if that takes
// longer than d.
func readWithin(t *testing.T, str Str, n int, d time.Duration) ([]byte, error) {
	t.Helper()
	type result struct {
		b   []byte
		err error
	}
	ch := make(chan result, 1)
	go func() {
		b := make([]byte, n)
		_, err := io.ReadFull(str, b)
		ch <- result{b, err}
	}()
	select {
	case r := <-ch:
		return r.b, r.err
	case <-time.After(d):
		t.Fatalf("read did not return within %v", d)
		return nil, nil
	}
}

// Stream ids are part of the wire contract: client streams are odd from 3,
// server streams even from 2, and both ends agree on every id.
func TestStreamIDs(t *testing.T) {
	forAll(t, func(t *testing.T, p pairing, tr transport) {
		client, server := setup(t, p, tr, 0, 0)
		defer func() { _ = client.Close() }()
		defer func() { _ = server.Close() }()
		check := func(opener, acceptor Sess, want []uint32) {
			for _, id := range want {
				str, err := opener.Open()
				if err != nil {
					t.Fatal(err)
				}
				// streams reach the remote with their first write
				if _, err := str.Write([]byte{1}); err != nil {
					t.Fatal(err)
				}
				type accepted struct {
					str Str
					err error
				}
				ch := make(chan accepted, 1)
				go func() {
					s, err := acceptor.Accept()
					ch <- accepted{s, err}
				}()
				var a accepted
				select {
				case a = <-ch:
				case <-time.After(10 * time.Second):
					t.Fatal("accept did not return within 10s")
				}
				if a.err != nil {
					t.Fatal(a.err)
				}
				if str.Id() != id || a.str.Id() != id {
					t.Errorf("stream ids: opener %d, acceptor %d, want %d", str.Id(), a.str.Id(), id)
				}
			}
		}
		check(client, server, []uint32{3, 5, 7})
		check(server, client, []uint32{2, 4})
	})
}
