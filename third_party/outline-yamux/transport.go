// Copyright 2026 The Outline Fork Authors
// SPDX-License-Identifier: Apache-2.0

// Package mux implements the outline-yamux-v1 transport. Shadowsocks remains
// end-to-end inside each logical stream; this package never sees access keys.
package mux

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
)

const Protocol = "outline-yamux-v1"
const MaxPacket = 65507

func sessionConfig() *yamux.Config {
	c := yamux.DefaultConfig()
	c.AcceptBacklog = 128
	c.KeepAliveInterval = 20 * time.Second
	c.ConnectionWriteTimeout = 10 * time.Second
	c.StreamOpenTimeout = 10 * time.Second
	c.StreamCloseTimeout = 30 * time.Second
	c.LogOutput = io.Discard // Do not log bearer paths or traffic metadata.
	return c
}

// Endpoint derives a separate versioned route. The family deployment uses its
// existing configuration hostname for the additive endpoint; other deployments
// can expose the same route on their existing WSS hostname.
func Endpoint(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	if u.Scheme != "wss" && u.Scheme != "ws" {
		return "", errors.New("yamux requires websocket transport")
	}
	if u.Hostname() == "assets.subx64.pro" {
		port := u.Port()
		u.Host = "updates.subx64.pro"
		if port != "" {
			u.Host = net.JoinHostPort(u.Host, port)
		}
	}
	u.Path = path.Join(path.Dir(u.Path), "mux-v1")
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

// wsConn treats binary WebSocket messages as a single reliable byte stream.
// Yamux serializes writes; the extra lock also protects close/control handling.
type wsConn struct {
	*websocket.Conn
	r   io.Reader
	wmu sync.Mutex
}

func (c *wsConn) Read(p []byte) (int, error) {
	for {
		if c.r == nil {
			kind, r, err := c.NextReader()
			if err != nil {
				return 0, err
			}
			if kind != websocket.BinaryMessage {
				return 0, errors.New("non-binary mux frame")
			}
			c.r = r
		}
		n, err := c.r.Read(p)
		if err == io.EOF {
			c.r = nil
			if n > 0 {
				return n, nil
			}
			continue
		}
		return n, err
	}
}

func (c *wsConn) Write(p []byte) (int, error) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if err := c.WriteMessage(websocket.BinaryMessage, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *wsConn) SetDeadline(t time.Time) error {
	if err := c.SetReadDeadline(t); err != nil {
		return err
	}
	return c.SetWriteDeadline(t)
}

type slot struct {
	mu      sync.Mutex
	session *yamux.Session
}

// Pool lazily maintains two TCP carriers and one UDP carrier per WSS endpoint.
// Closed sessions are replaced on the next new flow, without replaying data.
type Pool struct {
	mu    sync.Mutex
	slots map[string]*[3]slot
	next  atomic.Uint64
}

func (p *Pool) Reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, slots := range p.slots {
		for i := range slots {
			s := &slots[i]
			s.mu.Lock()
			if s.session != nil {
				s.session.Close()
				s.session = nil
			}
			s.mu.Unlock()
		}
	}
}

// Open connects through the supplied endpoint dialer so Android socket
// protection, split/TLS-fragment strategies and endpoint overrides are kept.
func (p *Pool) Open(ctx context.Context, raw string, dial func(context.Context) (net.Conn, error), udp bool) (net.Conn, error) {
	u, err := Endpoint(raw)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	if p.slots == nil {
		p.slots = make(map[string]*[3]slot)
	}
	slots := p.slots[u]
	if slots == nil {
		slots = new([3]slot)
		p.slots[u] = slots
	}
	p.mu.Unlock()
	index := int(p.next.Add(1) % 2)
	if udp {
		index = 2
	}
	s := &slots[index]
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.session == nil || s.session.IsClosed() {
		d := websocket.Dialer{NetDialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) },
			HandshakeTimeout: 10 * time.Second, Subprotocols: []string{Protocol}, EnableCompression: false}
		ws, response, err := d.DialContext(ctx, u, http.Header{"User-Agent": {"Outline"}})
		if response != nil && response.Body != nil {
			response.Body.Close()
		}
		if err != nil {
			return nil, fmt.Errorf("yamux websocket handshake: %w", err)
		}
		if ws.Subprotocol() != Protocol {
			ws.Close()
			return nil, errors.New("server does not support outline-yamux-v1")
		}
		ws.SetReadLimit(1 << 20)
		s.session, err = yamux.Client(&wsConn{Conn: ws}, sessionConfig())
		if err != nil {
			ws.Close()
			return nil, err
		}
	}
	stream, err := s.session.OpenStream()
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(10 * time.Second)
	if t, ok := ctx.Deadline(); ok && t.Before(deadline) {
		deadline = t
	}
	stream.SetWriteDeadline(deadline)
	mode := byte('T')
	if udp {
		mode = 'U'
	}
	if _, err := stream.Write([]byte{mode}); err != nil {
		stream.Close()
		return nil, err
	}
	stream.SetWriteDeadline(time.Time{})
	if udp {
		return &PacketConn{Conn: stream}, nil
	}
	return &StreamConn{Stream: stream}, nil
}

// StreamConn preserves TCP half-close for request/response protocols.
type StreamConn struct{ *yamux.Stream }

func (c *StreamConn) CloseWrite() error { return c.Stream.Close() }
func (c *StreamConn) CloseRead() error  { return c.Stream.SetReadDeadline(time.Now()) }
func (c *StreamConn) Close() error      { c.Stream.SetDeadline(time.Now()); return c.Stream.Close() }

// PacketConn frames each encrypted Shadowsocks datagram within its own stream.
// Large datagrams never spill into a following packet.
type PacketConn struct {
	net.Conn
	rmu, wmu sync.Mutex
}

func (c *PacketConn) Close() error {
	c.Conn.SetDeadline(time.Now())
	return c.Conn.Close()
}

func (c *PacketConn) Write(p []byte) (int, error) {
	if len(p) > MaxPacket {
		return 0, errors.New("datagram exceeds maximum size")
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	frame := make([]byte, 2+len(p))
	binary.BigEndian.PutUint16(frame, uint16(len(p)))
	copy(frame[2:], p)
	for len(frame) > 0 {
		n, err := c.Conn.Write(frame)
		if err != nil {
			return 0, err
		}
		frame = frame[n:]
	}
	return len(p), nil
}
func (c *PacketConn) Read(p []byte) (int, error) {
	c.rmu.Lock()
	defer c.rmu.Unlock()
	var header [2]byte
	if _, err := io.ReadFull(c.Conn, header[:]); err != nil {
		return 0, err
	}
	n := int(binary.BigEndian.Uint16(header[:]))
	if n > MaxPacket {
		return 0, errors.New("invalid datagram size")
	}
	if n > len(p) {
		_, err := io.CopyN(io.Discard, c.Conn, int64(n))
		if err != nil {
			return 0, err
		}
		return 0, io.ErrShortBuffer
	}
	return io.ReadFull(c.Conn, p[:n])
}
