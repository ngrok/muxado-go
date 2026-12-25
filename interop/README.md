# interop

Checks that the working tree still talks to the muxado that is already
deployed: released Go versions, in every client and server pairing. It is its
own Go module so that two versions of muxado can be linked into one test
binary, and so that the main module keeps no dependencies.

## Go releases

```sh
make interop                         # v2.1.0 and v2.0.0, as CI runs it
./interop/run.sh v2.0.2 -run TestEcho
```

`run.sh` exports the release from git into `interop/old` under another module
path, then runs the tests in all four pairings: old client with new server,
new client with old server, and each version with itself. The old/old pairing
is the control.

| Test | Checks |
| --- | --- |
| `TestEcho` | 72 concurrent streams opened from both ends, 0 B to 1 MB, odd write and read sizes |
| `TestMismatchedWindows` | different `MaxWindowSize` on each end, with 3-byte to 70 KB reads |
| `TestHeartbeat` | heartbeats and typed streams with each end on its own version |
| `TestCloseSemantics` | the error codes each end sees on stream close, session close and `Wait`, compared with old/old |
| `TestAcceptBacklog` | streams beyond the accept backlog are refused, the rest work |
| `TestStreamIDs` | client streams are odd from 3, server streams even from 2, and both ends agree |

`TestHeartbeat` runs without `-race` in `make interop`, because every release
so far has a data race on the DATA frame header when a stream closes while the
session writer still holds the frame. The PR that fixes the race should drop
that exception. Two runs can't share a checkout at once, since both use
`interop/old`.

## ngrok-rust

Tests against ngrok-rust's muxado crate, the one its SDKs ship, live on the
`interop-rust` branch rather than here, and run before a release: see that
branch's `interop/README.md`.

## Over a WAN

```sh
./interop/run.sh && ./interop/wan.sh delay 25ms rate 50mbit
```

Linux and root only. Runs each version against itself and the other over TLS
inside a network namespace shaped with netem, and writes `interop/wan.json`.
