// Copyright 2026 The Outline Fork Authors
// SPDX-License-Identifier: Apache-2.0

package mux

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
)

type Config struct {
	Listen      string `json:"listen"`
	Upstream    string `json:"upstream"`
	Path        string `json:"path"`
	MaxSessions int    `json:"max_sessions"`
	MaxStreams  int    `json:"max_streams"`
}

func (c Config) Validate() error {
	for _, address := range []string{c.Listen, c.Upstream} {
		host, _, err := net.SplitHostPort(address)
		if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
			return errors.New("listen and upstream must be literal loopback addresses")
		}
	}
	if !strings.HasPrefix(c.Path, "/") || !strings.HasSuffix(c.Path, "/mux-v1") || len(c.Path) < 40 {
		return errors.New("secret versioned endpoint path required")
	}
	if c.MaxSessions < 1 || c.MaxSessions > 1024 || c.MaxStreams < 1 || c.MaxStreams > 256 {
		return errors.New("invalid session/stream limit")
	}
	return nil
}

type Server struct {
	Config   Config
	mu       sync.Mutex
	sessions map[*yamux.Session]bool
	active   atomic.Int64
	accepted atomic.Uint64
	streams  atomic.Uint64
}

func (s *Server) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for session := range s.sessions {
		session.Close()
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" && !websocket.IsWebSocketUpgrade(r) {
		json.NewEncoder(w).Encode(map[string]any{"protocol": Protocol, "sessions": s.active.Load(), "accepted": s.accepted.Load(), "streams": s.streams.Load()})
		return
	}
	if r.URL.Path != s.Config.Path || !websocket.IsWebSocketUpgrade(r) {
		http.NotFound(w, r)
		return
	}
	hasProtocol := false
	for _, p := range websocket.Subprotocols(r) {
		if p == Protocol {
			hasProtocol = true
		}
	}
	if !hasProtocol {
		http.NotFound(w, r)
		return
	}
	if s.active.Add(1) > int64(s.Config.MaxSessions) {
		s.active.Add(-1)
		http.Error(w, "Busy", http.StatusServiceUnavailable)
		return
	}
	defer s.active.Add(-1)
	upgrade := websocket.Upgrader{Subprotocols: []string{Protocol}, CheckOrigin: func(*http.Request) bool { return true }, HandshakeTimeout: 5 * time.Second}
	ws, err := upgrade.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(1 << 20)
	session, err := yamux.Server(&wsConn{Conn: ws}, sessionConfig())
	if err != nil {
		ws.Close()
		return
	}
	s.mu.Lock()
	if s.sessions == nil {
		s.sessions = make(map[*yamux.Session]bool)
	}
	s.sessions[session] = true
	s.mu.Unlock()
	s.accepted.Add(1)
	defer func() { session.Close(); s.mu.Lock(); delete(s.sessions, session); s.mu.Unlock() }()
	limit := make(chan struct{}, s.Config.MaxStreams)
	for {
		stream, err := session.AcceptStream()
		if err != nil {
			return
		}
		select {
		case limit <- struct{}{}:
			go func() { defer func() { <-limit }(); s.streams.Add(1); s.relay(stream) }()
		default:
			stream.Close()
		}
	}
}

func (s *Server) relay(stream *yamux.Stream) {
	defer stream.Close()
	stream.SetReadDeadline(time.Now().Add(10 * time.Second))
	var mode [1]byte
	if _, err := io.ReadFull(stream, mode[:]); err != nil {
		return
	}
	stream.SetReadDeadline(time.Time{})
	if mode[0] != 'T' && mode[0] != 'U' {
		return
	}
	network := "tcp"
	if mode[0] == 'U' {
		network = "udp"
	}
	upstream, err := net.DialTimeout(network, s.Config.Upstream, 5*time.Second)
	if err != nil {
		return
	}
	defer upstream.Close()
	if network == "udp" {
		packets := &PacketConn{Conn: stream}
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer upstream.Close()
			buffer := make([]byte, MaxPacket)
			for {
				stream.SetReadDeadline(time.Now().Add(2 * time.Minute))
				n, err := packets.Read(buffer)
				if err != nil {
					return
				}
				if _, err = upstream.Write(buffer[:n]); err != nil {
					return
				}
			}
		}()
		buffer := make([]byte, MaxPacket)
		for {
			upstream.SetReadDeadline(time.Now().Add(2 * time.Minute))
			n, err := upstream.Read(buffer)
			if err != nil {
				break
			}
			stream.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if _, err = packets.Write(buffer[:n]); err != nil {
				break
			}
		}
		stream.SetReadDeadline(time.Now())
		upstream.Close()
		<-done
		return
	}
	done := make(chan struct{})
	go func() { defer close(done); io.Copy(upstream, stream); upstream.(*net.TCPConn).CloseWrite() }()
	io.Copy(stream, upstream)
	stream.Close()
	// Unblock both directions on a failed upstream while preserving normal FIN.
	upstream.Close()
	stream.SetReadDeadline(time.Now())
	<-done
}
