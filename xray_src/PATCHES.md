# Local Xray patches

Base: [XTLS/Xray-core v26.12.22](https://github.com/XTLS/Xray-core/releases/tag/v26.12.22),
commit `cb0b20ee851d7fd68a903756b0c6ae3cd6486349`.
Module: `v1.260327.1-0.20261222153708-cb0b20ee851d`.
Keep upstream licenses when updating. This embedded runtime includes local changes.

- Instance-scoped DNS/outbound references propagate to gRPC reconnects. Upstream
  now owns client cleanup per dialer and locks the outbound tag cache.
- Observatory error reports use synchronized immutable snapshots, including late
  errors from outbound workers after a probe has returned or the core is closing.
- Stats-wrapped readers preserve MultiBuffer and UDP destinations; upload accounting
  includes buffered writes. gRPC mixed reads do not replay consumed response headers.
- gRPC transfers owned payloads and uses size-aware pooled protobuf buffers;
  `XRAY_GRPC_BUFFER_POOL=off` restores the standard decoder. Close cancels RPCs safely.
- Native TPROXY UDP session keys include the original destination. The new
  app/proxyman/inbound listener retains the manager's 16 KiB queue watermark,
  batch reads and diagnostics. Upstream handles session cancellation and cleanup.
- Linux transparent UDP uses `recvmmsg` batches of up to eight without waiting to fill
  a batch; unsupported kernels use single reads. `XRAY_TPROXY_UDP_BATCH=off` disables it.
  Both paths reject truncation and publish only initialized bytes of receive buffers.
- RAM-only opt-in UDP counters record queue drops, replies and local acceptance;
  they do not prove remote delivery. Pipe reads avoid timers when data is ready;
  inactivity uses wrap-safe 32-bit atomics on MIPS.
- Sniffing deadlines use stopped timers; QUIC rejects unsupported headers before
  allocating handshake scratch buffers.
- Opt-in `randomized-chacha20` TLS fingerprint retains AES fallback and the hybrid
  ML-KEM/X25519 share required by REALITY. Certificate verification is unchanged.
- TUN, WireGuard and MASQUE config and core creator registration requires `xray_tun`,
  `xray_wireguard`, `xray_masque` tags. Default manager uses Linux TPROXY without gVisor.
  Upstream now uses its lightweight stack for optional TUN/WireGuard/MASQUE;
  the default manager still uses TPROXY. Extra UDP stats/ownership tests remain.
- Go 1.27.4 and the manager's gorilla/websocket pin are retained.
  x/crypto 0.61.0 retains the MIPS crypto overlay.
- Error paths release pooled UDP/read buffers and HTTP response bodies; nil core
  timers, malformed stats names, routing regexes and REALITY
  escapes return safely. Darwin TCP keepalive options use their correct values.
- SOCKS temporary UDP connections close their sockets only once, including the
  reentrant inactivity-timer callback and concurrent cleanup.
- Removed unreachable legacy reverse/VMess bodies, private unused state/helpers,
  redundant allocations and one-line package placeholders. Public APIs, registrations,
  generated schemas, optional protocols and active congestion algorithms remain.
- Test fixes synchronize workers and ownership, use temporary certificate/GeoData files,
  and follow optional protocol tags. External ECH tests skip under `-short`.

TCP batching, optional TUN TCP buffer sizes, UDP scheduler yielding and the TUN
payload-copy experiments were removed. Native TPROXY `recvmmsg` remains.
Grouped profiles use the built-in Observatory. VLESS outbounds require flat settings;
the manager still accepts old subscription JSON and translates it before startup.

Run `sh tests/check.sh` from the repository root and `go test ./...` in this module.
Optional tests: `go test -tags 'xray_tun xray_wireguard xray_masque' ./infra/conf ./core`.
Whole-module vet still reports upstream cancellation, protobuf lock-copy and unsafe
pointer diagnostics; a passing test suite does not resolve those diagnostics.
