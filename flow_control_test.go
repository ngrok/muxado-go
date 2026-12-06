package muxado

import (
	"bytes"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testPattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*31 + 17)
	}
	return b
}

// TestFlowControlAsymmetricWindows verifies that streams make forward progress
// and transfer data without deadlocking across equal and asymmetric peer
// MaxWindowSize configurations, both in-process and over loopback TCP.
//
// Muxado does not negotiate initial window sizes on the wire; each peer
// initializes both its outbound send window and inbound receive buffer to its
// local Config.MaxWindowSize. Any credit-batching scheme on the receiver must
// therefore never deadlock when recvWin/2 > senderWin (either because the
// receiver raised MaxWindowSize or because the sender lowered it).
func TestFlowControlAsymmetricWindows(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		senderWin  uint32
		recvWin    uint32
		totalBytes int
		writeChunk int
		readChunk  int
		useTCP     bool
	}{
		{
			name:       "equal_default_256KiB",
			senderWin:  256 * 1024,
			recvWin:    256 * 1024,
			totalBytes: 512 * 1024,
			writeChunk: 32 * 1024,
			readChunk:  32 * 1024,
		},
		{
			name:       "receiver_2x_sender",
			senderWin:  256 * 1024,
			recvWin:    512 * 1024,
			totalBytes: 512 * 1024,
			writeChunk: 32 * 1024,
			readChunk:  32 * 1024,
		},
		{
			name:       "receiver_above_2x_sender",
			senderWin:  256 * 1024,
			recvWin:    512*1024 + 2,
			totalBytes: 512 * 1024,
			writeChunk: 32 * 1024,
			readChunk:  32 * 1024,
		},
		{
			name:       "receiver_larger_1MiB",
			senderWin:  256 * 1024,
			recvWin:    1024 * 1024,
			totalBytes: 512 * 1024,
			writeChunk: 32 * 1024,
			readChunk:  32 * 1024,
		},
		{
			name:       "sender_smaller_64KiB_receiver_default",
			senderWin:  64 * 1024,
			recvWin:    256 * 1024,
			totalBytes: 192 * 1024,
			writeChunk: 32 * 1024,
			readChunk:  32 * 1024,
		},
		{
			name:       "tiny_sender_1KiB_receiver_1MiB",
			senderWin:  1024,
			recvWin:    1024 * 1024,
			totalBytes: 8 * 1024,
			writeChunk: 1024,
			readChunk:  256,
		},
		{
			name:       "single_byte_sender_window",
			senderWin:  1,
			recvWin:    256 * 1024,
			totalBytes: 32,
			writeChunk: 32,
			readChunk:  16,
		},
		{
			name:       "small_reads_asymmetric",
			senderWin:  64 * 1024,
			recvWin:    1024 * 1024,
			totalBytes: 192 * 1024,
			writeChunk: 32 * 1024,
			readChunk:  100,
		},
		{
			name:       "tcp_receiver_larger_1MiB",
			senderWin:  256 * 1024,
			recvWin:    1024 * 1024,
			totalBytes: 512 * 1024,
			writeChunk: 32 * 1024,
			readChunk:  32 * 1024,
			useTCP:     true,
		},
		{
			name:       "tcp_sender_smaller_64KiB",
			senderWin:  64 * 1024,
			recvWin:    256 * 1024,
			totalBytes: 192 * 1024,
			writeChunk: 32 * 1024,
			readChunk:  32 * 1024,
			useTCP:     true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var cConn, sConn io.ReadWriteCloser
			if tc.useTCP {
				cConn, sConn = tcpConnPair(t)
			} else {
				cConn, sConn = newFakeConnPair()
			}

			client := Client(cConn, &Config{MaxWindowSize: tc.senderWin})
			server := Server(sConn, &Config{MaxWindowSize: tc.recvWin})
			t.Cleanup(func() {
				_ = client.Close()
				_ = server.Close()
			})

			want := testPattern(tc.totalBytes)

			readErr := make(chan error, 1)
			go func() {
				str, err := server.AcceptStream()
				if err != nil {
					readErr <- fmt.Errorf("accept: %w", err)
					return
				}
				got := make([]byte, tc.totalBytes)
				off := 0
				for off < tc.totalBytes {
					end := min(off+tc.readChunk, tc.totalBytes)
					n, err := str.Read(got[off:end])
					off += n
					if err != nil {
						readErr <- fmt.Errorf("read at %d/%d: %w", off, tc.totalBytes, err)
						return
					}
				}
				if !bytes.Equal(got, want) {
					readErr <- fmt.Errorf("received payload mismatch")
					return
				}
				readErr <- nil
			}()

			writeErr := make(chan error, 1)
			go func() {
				str, err := client.OpenStream()
				if err != nil {
					writeErr <- fmt.Errorf("open: %w", err)
					return
				}
				for off := 0; off < tc.totalBytes; {
					end := min(off+tc.writeChunk, tc.totalBytes)
					n, err := str.Write(want[off:end])
					off += n
					if err != nil {
						writeErr <- fmt.Errorf("write at %d/%d: %w", off, tc.totalBytes, err)
						return
					}
				}
				writeErr <- nil
			}()

			select {
			case err := <-readErr:
				if err != nil {
					t.Fatalf("receiver failed: %v", err)
				}
			case <-time.After(2 * time.Second):
				_ = client.Close()
				_ = server.Close()
				t.Fatalf("flow control deadlock: senderWin=%d recvWin=%d totalBytes=%d", tc.senderWin, tc.recvWin, tc.totalBytes)
			}

			select {
			case err := <-writeErr:
				if err != nil {
					t.Fatalf("sender failed: %v", err)
				}
			case <-time.After(2 * time.Second):
				_ = client.Close()
				_ = server.Close()
				t.Fatalf("sender write did not finish: senderWin=%d recvWin=%d", tc.senderWin, tc.recvWin)
			}
		})
	}
}

// TestFlowControlPartialReadUnblocksSender verifies that reading a portion of
// the inbound buffer (leaving unread bytes buffered) still returns flow-control
// credit so a blocked sender can finish writing into the freed buffer space.
func TestFlowControlPartialReadUnblocksSender(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		senderWin   uint32
		recvWin     uint32
		extraBytes  int
		partialRead int
	}{
		{
			name:        "equal_256KiB",
			senderWin:   256 * 1024,
			recvWin:     256 * 1024,
			extraBytes:  16 * 1024,
			partialRead: 64 * 1024,
		},
		{
			name:        "asymmetric_64KiB_256KiB",
			senderWin:   64 * 1024,
			recvWin:     256 * 1024,
			extraBytes:  16 * 1024,
			partialRead: 32 * 1024,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cConn, sConn := newFakeConnPair()
			client := Client(cConn, &Config{MaxWindowSize: tc.senderWin})
			server := Server(sConn, &Config{MaxWindowSize: tc.recvWin})
			t.Cleanup(func() {
				_ = client.Close()
				_ = server.Close()
			})

			totalBytes := int(tc.senderWin) + tc.extraBytes
			want := testPattern(totalBytes)

			writeFinished := make(chan struct{})
			writeErr := make(chan error, 1)
			go func() {
				str, err := client.OpenStream()
				if err != nil {
					close(writeFinished)
					writeErr <- fmt.Errorf("open: %w", err)
					return
				}
				_, err = str.Write(want)
				close(writeFinished)
				writeErr <- err
			}()

			readErr := make(chan error, 1)
			go func() {
				str, err := server.AcceptStream()
				if err != nil {
					readErr <- fmt.Errorf("accept: %w", err)
					return
				}
				got := make([]byte, totalBytes)
				// Consume only partialRead bytes, leaving unread data in the
				// inbound buffer so a naive "flush only when empty" rule cannot fire.
				if _, err := io.ReadFull(str, got[:tc.partialRead]); err != nil {
					readErr <- fmt.Errorf("partial read: %w", err)
					return
				}
				// Wait for the sender's Write to complete using the freed space.
				select {
				case <-writeFinished:
				case <-time.After(2 * time.Second):
					readErr <- fmt.Errorf("deadlock: sender Write blocked after partial read of %d bytes", tc.partialRead)
					return
				}
				if _, err := io.ReadFull(str, got[tc.partialRead:]); err != nil {
					readErr <- fmt.Errorf("remaining read: %w", err)
					return
				}
				if !bytes.Equal(got, want) {
					readErr <- fmt.Errorf("received payload mismatch")
					return
				}
				readErr <- nil
			}()

			if err := <-readErr; err != nil {
				_ = client.Close()
				_ = server.Close()
				t.Fatal(err)
			}
			if err := <-writeErr; err != nil {
				t.Fatalf("sender failed: %v", err)
			}
		})
	}
}

// TestFlowControlBidirectionalAsymmetric verifies simultaneous full-duplex
// transfers when MaxWindowSize differs between peers (client 64 KiB, server 512 KiB).
// Client sends 256 KiB (4x its send window) while server concurrently sends
// 64 KiB (within client's receive buffer so no FlowControlError can occur).
func TestFlowControlBidirectionalAsymmetric(t *testing.T) {
	t.Parallel()

	cConn, sConn := tcpConnPair(t)
	client := Client(cConn, &Config{MaxWindowSize: 64 * 1024})
	server := Server(sConn, &Config{MaxWindowSize: 512 * 1024})
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})

	const (
		clientSendBytes = 256 * 1024
		serverSendBytes = 64 * 1024
	)
	cPayload := testPattern(clientSendBytes)
	sPayload := testPattern(serverSendBytes)
	for i := range sPayload {
		sPayload[i] ^= 0xAA
	}

	cStr, err := client.OpenStream()
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	done := make(chan error, 4)

	// Client write (sends SYN + payload exceeding client's 64 KiB window)
	go func() {
		_, err := cStr.Write(cPayload)
		done <- err
	}()

	sStr, err := server.AcceptStream()
	if err != nil {
		t.Fatalf("accept: %v", err)
	}

	// Server write (concurrent reverse traffic within client's 64 KiB buffer)
	go func() {
		_, err := sStr.Write(sPayload)
		done <- err
	}()

	// Server read
	go func() {
		got := make([]byte, clientSendBytes)
		if _, err := io.ReadFull(sStr, got); err != nil {
			done <- fmt.Errorf("server read: %w", err)
			return
		}
		if !bytes.Equal(got, cPayload) {
			done <- fmt.Errorf("server payload mismatch")
			return
		}
		done <- nil
	}()

	// Client read
	go func() {
		got := make([]byte, serverSendBytes)
		if _, err := io.ReadFull(cStr, got); err != nil {
			done <- fmt.Errorf("client read: %w", err)
			return
		}
		if !bytes.Equal(got, sPayload) {
			done <- fmt.Errorf("client payload mismatch")
			return
		}
		done <- nil
	}()

	timeout := time.After(3 * time.Second)
	for range 4 {
		select {
		case err := <-done:
			if err != nil {
				_ = client.Close()
				_ = server.Close()
				t.Fatal(err)
			}
		case <-timeout:
			_ = client.Close()
			_ = server.Close()
			t.Fatal("bidirectional asymmetric flow control deadlock")
		}
	}
}

// TestFlowControlConcurrentReadersAsymmetric verifies that concurrent Read calls
// on a single stream never drop window credit or deadlock under asymmetric windows.
func TestFlowControlConcurrentReadersAsymmetric(t *testing.T) {
	t.Parallel()

	cConn, sConn := newFakeConnPair()
	client := Client(cConn, &Config{MaxWindowSize: 64 * 1024})
	server := Server(sConn, &Config{MaxWindowSize: 256 * 1024})
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})

	const totalBytes = 256 * 1024
	var readTotal atomic.Int64

	readDone := make(chan error, 1)
	go func() {
		str, err := server.AcceptStream()
		if err != nil {
			readDone <- fmt.Errorf("accept: %w", err)
			return
		}
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				buf := make([]byte, 4096)
				for {
					n, err := str.Read(buf)
					if n > 0 {
						readTotal.Add(int64(n))
					}
					if err != nil {
						return
					}
				}
			})
		}
		wg.Wait()
		if got := readTotal.Load(); got != totalBytes {
			readDone <- fmt.Errorf("read %d bytes, want %d", got, totalBytes)
			return
		}
		readDone <- nil
	}()

	writeDone := make(chan error, 1)
	go func() {
		str, err := client.OpenStream()
		if err != nil {
			writeDone <- fmt.Errorf("open: %w", err)
			return
		}
		if _, err := str.Write(make([]byte, totalBytes)); err != nil {
			writeDone <- fmt.Errorf("write: %w", err)
			return
		}
		writeDone <- str.CloseWrite()
	}()

	select {
	case err := <-readDone:
		if err != nil {
			t.Fatalf("readers failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		_ = client.Close()
		_ = server.Close()
		t.Fatalf("concurrent readers deadlock (read %d/%d bytes)", readTotal.Load(), totalBytes)
	}

	if err := <-writeDone; err != nil {
		t.Fatalf("writer failed: %v", err)
	}
}
