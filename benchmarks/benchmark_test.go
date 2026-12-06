package benchmarks

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	muxado "golang.ngrok.com/muxado/v2"
	"golang.org/x/crypto/ssh"
)

const (
	// Shared per-stream buffer size for writes, reads, and echoes so all
	// multiplexers see identical chunk sizes and zero per-stream harness
	// buffer allocations.
	ioBufSize = 32 * 1024

	// Normalized flow-control window and accept backlog for configurable
	// multiplexers (muxado and yamux).
	streamWindowSize = 256 * 1024
	acceptBacklog    = 256
)

type muxSession interface {
	OpenStream() (muxStream, error)
	AcceptStream() (muxStream, error)
	Close() error
}

type muxStream interface {
	Read([]byte) (int, error)
	Write([]byte) (int, error)
	Close() error
}

type transportFactory func() (client, server net.Conn, err error)
type sessionFactory func(conn net.Conn, isServer bool) (muxSession, error)

type adaptor struct {
	name      string
	transport transportFactory
	session   sessionFactory
}

// Each adaptor uses a single layer of encryption: muxado and yamux run over
// TLS, while ssh runs over raw TCP because SSH encrypts its own transport.
var adaptors = []adaptor{
	{name: "muxado", transport: tlsTransport, session: newMuxadoAdaptor},
	{name: "yamux", transport: tlsTransport, session: newYamuxAdaptor},
	{name: "ssh", transport: tcpTransport, session: newSSHAdaptor},
}

type scenario struct {
	payloadName string
	payloadSize int64
	streams     int
}

// Scenarios span 1B..32MB payloads across 1..256 concurrent streams.
// 32MB x 256 streams is omitted because each round-trip iteration would
// transfer 16 GiB (256 * 32 MiB * 2).
var scenarios = []scenario{
	{"1B", 1, 1},
	{"1KB", 1024, 1},
	{"1MB", 1024 * 1024, 1},
	{"32MB", 32 * 1024 * 1024, 1},

	{"1B", 1, 4},
	{"1KB", 1024, 4},
	{"1MB", 1024 * 1024, 4},
	{"32MB", 32 * 1024 * 1024, 4},

	{"1B", 1, 8},
	{"1KB", 1024, 8},
	{"1MB", 1024 * 1024, 8},
	{"32MB", 32 * 1024 * 1024, 8},

	{"1B", 1, 64},
	{"1KB", 1024, 64},
	{"1MB", 1024 * 1024, 64},
	{"32MB", 32 * 1024 * 1024, 64},

	{"1B", 1, 256},
	{"1KB", 1024, 256},
	{"1MB", 1024 * 1024, 256},
}

// BenchmarkStream compares stream multiplexing latency, throughput, and
// allocations across payload sizes and concurrency levels.
//
// Sub-benchmark names follow benchstat's key=value convention so results can
// be compared directly with:
//
//	benchstat -row /payload,/streams -col /mux bench.txt
func BenchmarkStream(b *testing.B) {
	for _, sc := range scenarios {
		name := fmt.Sprintf("payload=%s/streams=%d", sc.payloadName, sc.streams)
		b.Run(name, func(b *testing.B) {
			for _, a := range adaptors {
				b.Run("mux="+a.name, func(b *testing.B) {
					runBenchmark(b, a, sc.payloadSize, sc.streams)
				})
			}
		})
	}
}

func runBenchmark(b *testing.B, a adaptor, payloadSize int64, concurrency int) {
	clientConn, serverConn, err := a.transport()
	if err != nil {
		b.Fatalf("transport setup failed: %v", err)
	}

	var (
		clientSess muxSession
		serverSess muxSession
		clientErr  error
		serverErr  error
		setupWg    sync.WaitGroup
	)
	setupWg.Add(2)
	go func() {
		defer setupWg.Done()
		serverSess, serverErr = a.session(serverConn, true)
	}()
	go func() {
		defer setupWg.Done()
		clientSess, clientErr = a.session(clientConn, false)
	}()
	setupWg.Wait()

	if serverErr != nil || clientErr != nil {
		if serverSess != nil {
			_ = serverSess.Close()
		} else {
			_ = serverConn.Close()
		}
		if clientSess != nil {
			_ = clientSess.Close()
		} else {
			_ = clientConn.Close()
		}
		b.Fatalf("session setup failed: server=%v client=%v", serverErr, clientErr)
	}

	var closing atomic.Bool
	var serverWg sync.WaitGroup
	serverWg.Add(1)
	go func() {
		defer serverWg.Done()
		serveEcho(b, serverSess, payloadSize, &closing)
	}()

	b.Cleanup(func() {
		closing.Store(true)
		_ = clientSess.Close()
		_ = serverSess.Close()
		serverWg.Wait()
	})

	// Each stream writes payloadSize bytes and reads back the echoed
	// payloadSize bytes, so total bytes transferred per op is 2 * payload * concurrency.
	b.SetBytes(payloadSize * int64(concurrency) * 2)

	for b.Loop() {
		if b.Failed() {
			break
		}
		var wg sync.WaitGroup
		wg.Add(concurrency)
		start := make(chan struct{})
		for range concurrency {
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
					if err := discardN(str, payloadSize); err != nil {
						b.Errorf("client read failed: %v", err)
					}
				}()

				if err := writeN(str, payloadSize); err != nil {
					b.Errorf("client write failed: %v", err)
					// Close immediately so the concurrent reader cannot
					// block forever waiting for echoed bytes.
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
}

func serveEcho(b *testing.B, sess muxSession, expectedSize int64, closing *atomic.Bool) {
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
		go func(s muxStream) {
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

var (
	sourceBuf = bytes.Repeat([]byte("0123456789abcdef"), ioBufSize/16)
	bufPool   = sync.Pool{
		New: func() any {
			buf := make([]byte, ioBufSize)
			return &buf
		},
	}
)

func writeN(w io.Writer, n int64) error {
	for rem := n; rem > 0; {
		chunk := min(rem, int64(len(sourceBuf)))
		nw, err := w.Write(sourceBuf[:chunk])
		rem -= int64(nw)
		if err != nil {
			return err
		}
	}
	return nil
}

func discardN(r io.Reader, n int64) error {
	bp := bufPool.Get().(*[]byte)
	defer bufPool.Put(bp)
	buf := *bp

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
	bp := bufPool.Get().(*[]byte)
	defer bufPool.Put(bp)
	buf := *bp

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

func tcpTransport() (net.Conn, net.Conn, error) {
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

var (
	tlsConfigsOnce sync.Once
	tlsConfigsErr  error
	clientTLSConf  *tls.Config
	serverTLSConf  *tls.Config
)

func initTLSConfigs() error {
	tlsConfigsOnce.Do(func() {
		caTLS, caCert, err := genCert("Snakeoil CA", nil, nil)
		if err != nil {
			tlsConfigsErr = err
			return
		}
		roots := x509.NewCertPool()
		roots.AddCert(caCert)

		serverCert, _, err := genCert("snakeoil.dev", caCert, caTLS.PrivateKey)
		if err != nil {
			tlsConfigsErr = err
			return
		}

		clientTLSConf = &tls.Config{
			RootCAs:    roots,
			ServerName: "snakeoil.dev",
		}
		serverTLSConf = &tls.Config{
			Certificates: []tls.Certificate{*serverCert},
		}
	})
	return tlsConfigsErr
}

func tlsTransport() (net.Conn, net.Conn, error) {
	if err := initTLSConfigs(); err != nil {
		return nil, nil, err
	}
	c, s, err := tcpTransport()
	if err != nil {
		return nil, nil, err
	}

	clientConn := tls.Client(c, clientTLSConf.Clone())
	serverConn := tls.Server(s, serverTLSConf.Clone())

	errCh := make(chan error, 2)
	go func() { errCh <- clientConn.Handshake() }()
	go func() { errCh <- serverConn.Handshake() }()
	for range 2 {
		if err := <-errCh; err != nil {
			_ = clientConn.Close()
			_ = serverConn.Close()
			return nil, nil, err
		}
	}
	return clientConn, serverConn, nil
}

func genCert(cn string, parent *x509.Certificate, parentKey any) (*tls.Certificate, *x509.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serialNumberLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serialNumber, err := rand.Int(rand.Reader, serialNumberLimit)
	if err != nil {
		return nil, nil, err
	}
	template := x509.Certificate{
		SerialNumber: serialNumber,
		Subject: pkix.Name{
			CommonName: cn,
		},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		DNSNames:              []string{cn},
	}
	signerKey := any(key)
	if parent == nil {
		template.IsCA = true
		template.KeyUsage |= x509.KeyUsageCertSign
		parent = &template
	} else {
		template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		signerKey = parentKey
	}
	certBytes, err := x509.CreateCertificate(rand.Reader, &template, parent, &key.PublicKey, signerKey)
	if err != nil {
		return nil, nil, err
	}
	x509Cert, err := x509.ParseCertificate(certBytes)
	if err != nil {
		return nil, nil, err
	}

	return &tls.Certificate{
		Certificate: [][]byte{certBytes},
		PrivateKey:  key,
	}, x509Cert, nil
}

type muxadoAdaptor struct {
	muxado.Session
}

func (a *muxadoAdaptor) OpenStream() (muxStream, error) {
	return a.Session.OpenStream()
}

func (a *muxadoAdaptor) AcceptStream() (muxStream, error) {
	return a.Session.AcceptStream()
}

func newMuxadoAdaptor(conn net.Conn, isServer bool) (muxSession, error) {
	cfg := &muxado.Config{
		MaxWindowSize: streamWindowSize,
		AcceptBacklog: acceptBacklog,
	}
	newSess := muxado.Client
	if isServer {
		newSess = muxado.Server
	}
	return &muxadoAdaptor{newSess(conn, cfg)}, nil
}

type yamuxAdaptor struct {
	*yamux.Session
}

func (a *yamuxAdaptor) OpenStream() (muxStream, error) {
	return a.Session.OpenStream()
}

func (a *yamuxAdaptor) AcceptStream() (muxStream, error) {
	return a.Session.AcceptStream()
}

func newYamuxAdaptor(conn net.Conn, isServer bool) (muxSession, error) {
	cfg := yamux.DefaultConfig()
	cfg.MaxStreamWindowSize = streamWindowSize
	cfg.AcceptBacklog = acceptBacklog
	cfg.EnableKeepAlive = false
	cfg.StreamOpenTimeout = 0
	cfg.StreamCloseTimeout = 0
	cfg.LogOutput = io.Discard

	newSess := yamux.Client
	if isServer {
		newSess = yamux.Server
	}
	sess, err := newSess(conn, cfg)
	if err != nil {
		return nil, err
	}
	return &yamuxAdaptor{sess}, nil
}

var (
	sshHostKeyOnce sync.Once
	sshHostKeyErr  error
	sshHostSigner  ssh.Signer
)

func initSSHHostKey() error {
	sshHostKeyOnce.Do(func() {
		privKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			sshHostKeyErr = err
			return
		}
		signer, err := ssh.NewSignerFromKey(privKey)
		if err != nil {
			sshHostKeyErr = err
			return
		}
		sshHostSigner = signer
	})
	return sshHostKeyErr
}

type sshAdaptor struct {
	ssh.Conn
	channels <-chan ssh.NewChannel
}

func (a *sshAdaptor) OpenStream() (muxStream, error) {
	c, reqs, err := a.OpenChannel("bench", nil)
	if err != nil {
		return nil, err
	}
	go ssh.DiscardRequests(reqs)
	return c, nil
}

func (a *sshAdaptor) AcceptStream() (muxStream, error) {
	newChannel, ok := <-a.channels
	if !ok {
		return nil, errors.New("SSH session closed")
	}
	channel, reqs, err := newChannel.Accept()
	if err != nil {
		return nil, err
	}
	go ssh.DiscardRequests(reqs)
	return channel, nil
}

func newSSHAdaptor(conn net.Conn, isServer bool) (muxSession, error) {
	var (
		sshConn        ssh.Conn
		newChannels    <-chan ssh.NewChannel
		globalRequests <-chan *ssh.Request
		err            error
	)
	if isServer {
		if err := initSSHHostKey(); err != nil {
			return nil, err
		}
		sconf := &ssh.ServerConfig{NoClientAuth: true}
		sconf.AddHostKey(sshHostSigner)
		sshConn, newChannels, globalRequests, err = ssh.NewServerConn(conn, sconf)
	} else {
		cconf := &ssh.ClientConfig{
			HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		}
		sshConn, newChannels, globalRequests, err = ssh.NewClientConn(conn, "", cconf)
	}
	if err != nil {
		return nil, err
	}
	go ssh.DiscardRequests(globalRequests)
	return &sshAdaptor{sshConn, newChannels}, nil
}
