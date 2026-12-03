# outline-yamux-v1

Experimental transport library and loopback relay, built on Yamux v0.1.2 over
binary WebSocket messages. The Android UI opt-in is disabled by default.
Two lazily opened carriers handle TCP flows and one handles UDP associations.
Shadowsocks encryption, authentication and per-user accounting remain inside
each logical stream, using existing keys.

Each stream begins with `T` (encrypted TCP byte stream) or `U` (encrypted UDP
datagrams with unsigned big-endian 16-bit lengths). The WebSocket subprotocol
must be `outline-yamux-v1`, with a versioned secret `/mux-v1` route. TCP FIN
maps to a Yamux half-close. UDP datagrams are limited to 65507 bytes. A dead
carrier is replaced for new flows; existing application connections are not
replayed. Network changes and VPN shutdown close the client's pooled carriers.

The family WSS deployment exposes the overlay on `updates.subx64.pro:2443`
alongside unchanged `assets.subx64.pro:2443` ordinary WSS. `Endpoint` maps this
specific hostname and derives the versioned path from the existing profile.
For other deployments it retains the profile hostname. No keys are rewritten.

Server: `go build ./cmd/relay`, then run with `-config /private/path/config.json`.
The configuration requires literal loopback listen/upstream addresses, a secret
versioned path and bounded session/stream limits. `-check` validates and exits.
The loopback-only `/healthz` reports counts without credentials or destinations.

Tests: `go test -race ./...` and `go vet ./...` in this module. The fork's
`client/go/outline/cmd/yamuxprobe` additionally tests real encrypted HTTPS and
UDP DNS using a private provider YAML file, with optional delayed recheck for
restart testing. Do not commit private profiles.

Server deployment is the separate Ansible `wss/yamux.yml` overlay in the
outline_failover project. Keep that project's `wss/yamux` copy synchronized with
this module. The transport is experimental and unsupported by stock clients.

This module is Apache-2.0; Hashicorp Yamux is unmodified MPL-2.0 software, with
the license included in `YAMUX_LICENSE`.
