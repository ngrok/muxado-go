// Package benchmarks compares muxado against other Go stream multiplexing
// libraries (yamux and golang.org/x/crypto/ssh). It is a separate Go module
// so benchmark-only dependencies are not pulled into the main muxado module.
//
// # Fairness and Configuration Notes
//
// All adaptors are benchmarked as single-encrypted stream multiplexers over
// loopback TCP:
//   - muxado and yamux run over TLS 1.3 (because neither encrypts on its own).
//   - ssh runs over raw TCP (because SSH always encrypts its transport with
//     AEAD; wrapping it in TLS would double-encrypt every byte).
//
// Configurable parameters are aligned where supported:
//   - Per-stream receive window: 256 KiB for muxado and yamux (ssh uses a
//     non-configurable 2 MiB channel window).
//   - Accept backlog: 256 for muxado and yamux (ssh uses a non-configurable
//     16-entry incoming channel buffer with reader-loop backpressure).
//   - Keepalives and per-stream open/close timers are disabled in yamux to
//     match plain muxado (without Heartbeat) and ssh.
//
// Remaining protocol differences are inherent to each library:
//   - muxado and yamux support 0-RTT stream open; ssh requires a 1-RTT
//     channel-open confirmation handshake.
//   - muxado sends a flow-control window update on every Read; yamux batches
//     updates until >= 128 KiB has been read; ssh batches updates until > 96 KiB
//     (3 * 32 KiB) of its 2 MiB receive window is outstanding.
//
// All read, write, and echo loops use pooled 32 KiB buffers so benchmark
// harness allocations and chunk-size differences (such as io.Discard's 8 KiB
// ReadFrom buffer) do not skew results.
package benchmarks
