package mux

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestMultiplexTCPUDPAndReconnect(t *testing.T) {
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	udp, err := net.ListenPacket("udp", tcp.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	go func() {
		for {
			conn, err := tcp.Accept()
			if err != nil {
				return
			}
			go func() { defer conn.Close(); data, _ := io.ReadAll(conn); conn.Write(data) }()
		}
	}()
	go func() {
		buffer := make([]byte, MaxPacket)
		for {
			n, addr, err := udp.ReadFrom(buffer)
			if err != nil {
				return
			}
			udp.WriteTo(buffer[:n], addr)
		}
	}()
	server := &Server{Config: Config{Upstream: tcp.Addr().String(), Path: "/0123456789012345678901234567890123456789/mux-v1", MaxSessions: 16, MaxStreams: 128}}
	httpServer := httptest.NewServer(server)
	defer httpServer.Close()
	defer server.Close()
	raw := "ws" + httpServer.URL[4:] + "/0123456789012345678901234567890123456789/tcp"
	dial := func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", httpServer.Listener.Addr().String())
	}
	pool := &Pool{}
	defer pool.Reset()
	check := func(udp bool) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, err := pool.Open(ctx, raw, dial, udp)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		data := bytes.Repeat([]byte("payload"), 1024)
		if _, err = conn.Write(data); err != nil {
			t.Error(err)
			return
		}
		if !udp {
			conn.(*StreamConn).CloseWrite()
		}
		result := make([]byte, len(data))
		if _, err = io.ReadFull(conn, result); err != nil {
			t.Error(err)
			return
		}
		if !bytes.Equal(data, result) {
			t.Error("payload mismatch")
		}
	}
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); check(false) }()
	}
	wg.Wait()
	check(true)
	check(true)
	if got := server.accepted.Load(); got != 3 {
		t.Fatalf("opened %d carriers, want 3", got)
	}
	server.Close() // A dead transport must be replaced for the next flow.
	deadline := time.Now().Add(3 * time.Second)
	for server.active.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	check(false)
	if got := server.accepted.Load(); got != 4 {
		t.Fatalf("reconnect opened %d carriers, want 4", got)
	}
	pool.Reset()
	check(false)
}

func TestPacketBoundaries(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	writer, reader := &PacketConn{Conn: a}, &PacketConn{Conn: b}
	go func() { writer.Write(bytes.Repeat([]byte{1}, MaxPacket)); writer.Write([]byte("next")) }()
	if _, err := reader.Read(make([]byte, 1)); err != io.ErrShortBuffer {
		t.Fatalf("short read: %v", err)
	}
	buffer := make([]byte, 100)
	n, err := reader.Read(buffer)
	if err != nil || string(buffer[:n]) != "next" {
		t.Fatalf("packet boundary lost: %d %v", n, err)
	}
	if _, err = writer.Write(make([]byte, MaxPacket+1)); err == nil {
		t.Fatal("oversize accepted")
	}
}

func TestCloseUnblocksPacketReceiver(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	conn := &PacketConn{Conn: a}
	done := make(chan error, 1)
	go func() { _, err := conn.Read(make([]byte, 64)); done <- err }()
	conn.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("closed receiver returned no error")
		}
	case <-time.After(time.Second):
		t.Fatal("close did not unblock packet receiver")
	}
}

func TestCanceledOpenDoesNotDial(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	pool := &Pool{}
	_, err := pool.Open(ctx, "ws://localhost/secret/tcp", func(context.Context) (net.Conn, error) {
		t.Error("canceled open dialed the network")
		return nil, context.Canceled
	}, false)
	if err != context.Canceled {
		t.Fatal(err)
	}
}

func TestEndpoint(t *testing.T) {
	got, err := Endpoint("wss://assets.subx64.pro:2443/secret/tcp")
	if err != nil || got != "wss://updates.subx64.pro:2443/secret/mux-v1" {
		t.Fatal(got, err)
	}
}

func TestNonProtocolRequestsStayClosed(t *testing.T) {
	s := &Server{Config: Config{Path: "/secret/mux-v1", MaxSessions: 1, MaxStreams: 1}}
	for _, p := range []string{"/", "/secret/mux-v1", "/other"} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, nil))
		if w.Code != 404 {
			t.Fatal(w.Code)
		}
	}
}
