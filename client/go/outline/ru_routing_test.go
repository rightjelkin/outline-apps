// Copyright 2026 The Outline Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package outline

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.getoutline.org/sdk/network/packetrelay"
	"golang.getoutline.org/sdk/transport"
	"golang.org/x/net/dns/dnsmessage"
	"localhost/client/go/outline/configregistry"
)

func dnsRequest(t *testing.T, names ...string) []byte {
	t.Helper()
	msg := dnsmessage.Message{Header: dnsmessage.Header{ID: 42}}
	for _, name := range names {
		msg.Questions = append(msg.Questions, dnsmessage.Question{
			Name: dnsmessage.MustNewName(name), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET,
		})
	}
	p, err := msg.Pack()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRussianDNSQuestion(t *testing.T) {
	for _, test := range []struct {
		names []string
		want  bool
	}{
		{[]string{"WWW.Example.RU."}, true},
		{[]string{"example.su."}, true},
		{[]string{"xn--e1afmkfd.xn--p1ai."}, true},
		{[]string{"ru.example.com."}, false},
		{[]string{"example.ru.com."}, false},
		{[]string{"example.ru.", "example.com."}, false},
		{nil, false},
	} {
		if got := isRussianDNSQuestion(dnsRequest(t, test.names...)); got != test.want {
			t.Errorf("isRussianDNSQuestion(%v) = %v, want %v", test.names, got, test.want)
		}
	}
	if isRussianDNSQuestion([]byte{0, 1}) {
		t.Fatal("malformed DNS message classified as Russian")
	}
}

func TestCachedRussianPrefixes(t *testing.T) {
	dir := t.TempDir()
	r := newRURouting(dir, nil, nil)
	ru := netip.MustParseAddr("203.0.113.35")
	bundledRU := netip.MustParseAddr("77.88.8.8")
	if !r.contains(bundledRU) || r.contains(ru) {
		t.Fatal("missing cache did not use the bundled zone")
	}
	var zone strings.Builder
	for i := range 120 {
		fmt.Fprintf(&zone, "203.0.113.%d/32\n", i)
	}
	if err := cacheRUZone(r.cache, []byte(zone.String())); err != nil {
		t.Fatal(err)
	}
	r = newRURouting(dir, nil, nil)
	if !r.contains(ru) || r.contains(bundledRU) {
		t.Fatal("cached prefixes not loaded or applied to the wrong address")
	}
	if err := os.WriteFile(r.cache, []byte(zone.String()+"10.0.0.0/8\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r = newRURouting(dir, nil, nil)
	if !r.contains(bundledRU) || r.contains(ru) {
		t.Fatal("invalid cache did not use the bundled zone")
	}
}

type unavailableZoneTransport struct{}

func (unavailableZoneTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("source unavailable")
}

func TestUnavailableRussianPrefixSourceKeepsFallback(t *testing.T) {
	r := newRURouting(t.TempDir(), nil, nil)
	client := &http.Client{Transport: unavailableZoneTransport{}}
	if err := r.download(context.Background(), client); err == nil {
		t.Fatal("download should fail with an unavailable source")
	}
	if !r.contains(netip.MustParseAddr("77.88.8.8")) || r.contains(netip.MustParseAddr("1.1.1.1")) {
		t.Fatal("unavailable source changed offline routing")
	}
}

func TestTCPDNSRoutesEachQuestion(t *testing.T) {
	dialed := make(chan string, 2)
	dial := func(want string) configregistry.DialFunc[transport.StreamConn] {
		return func(_ context.Context, addr string) (transport.StreamConn, error) {
			if want != addr {
				return nil, fmt.Errorf("unexpected DNS endpoint %s; want %s", addr, want)
			}
			dialed <- addr
			local, remote := net.Pipe()
			go func() {
				defer remote.Close()
				if frame, err := readDNSFrame(remote); err == nil {
					frame[4] |= 0x80 // Turn the query header into a test response.
					_, _ = remote.Write(frame)
				}
			}()
			return &splitDNSStream{Conn: local, writer: local}, nil
		}
	}
	c := newSplitDNSStream(context.Background(), dial(vpnDNS.String()), dial(ruDNS.String()))
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(time.Second))
	for _, test := range []struct{ name, want string }{
		{"service.ru.", ruDNS.String()},
		{"service.example.", vpnDNS.String()},
	} {
		query := dnsRequest(t, test.name)
		frame := append(binary.BigEndian.AppendUint16(nil, uint16(len(query))), query...)
		if _, err := c.Write(frame); err != nil {
			t.Fatal(err)
		}
		reply, err := readDNSFrame(c)
		if err != nil || reply[4]&0x80 == 0 {
			t.Fatalf("DNS response missing: %v", err)
		}
		if got := <-dialed; got != test.want {
			t.Fatalf("DNS query for %s went to %s, want %s", test.name, got, test.want)
		}
	}
}

type echoRelay string

func (r echoRelay) NewAssociation() (packetrelay.PacketSender, packetrelay.PacketReceiver, error) {
	a := &echoAssociation{label: string(r), packets: make(chan echoResult, 4), done: make(chan struct{})}
	return a, a, nil
}

type echoResult struct {
	label string
	addr  netip.AddrPort
}

type echoAssociation struct {
	label     string
	packets   chan echoResult
	done      chan struct{}
	closeOnce sync.Once
}

func (a *echoAssociation) SendPacket(_ []byte, dest netip.AddrPort) error {
	select {
	case <-a.done:
		return packetrelay.ErrClosed
	case a.packets <- echoResult{a.label, dest}:
		return nil
	}
}

func (a *echoAssociation) Close() error {
	a.closeOnce.Do(func() { close(a.done) })
	return nil
}

func (a *echoAssociation) ReceivePackets(handler packetrelay.PacketHandler) error {
	for {
		select {
		case <-a.done:
			return packetrelay.ErrClosed
		case packet := <-a.packets:
			if err := handler.HandlePacket([]byte(packet.label), packet.addr); err != nil {
				return err
			}
		}
	}
}

type echoHandler chan echoResult

func (h echoHandler) HandlePacket(p []byte, addr netip.AddrPort) error {
	h <- echoResult{string(p), addr}
	return nil
}

func TestSplitUDPPreservesBothDestinations(t *testing.T) {
	ru := netip.MustParseAddrPort("203.0.113.5:443")
	foreign := netip.MustParseAddrPort("192.0.2.5:443")
	relay := &splitPacketRelay{tunnel: echoRelay("tunnel"), direct: echoRelay("direct"),
		useDirect: func(_ []byte, addr netip.AddrPort) bool { return addr == ru },
	}
	s, r, err := relay.NewAssociation()
	if err != nil {
		t.Fatal(err)
	}
	replies := make(echoHandler, 2)
	received := make(chan error, 1)
	go func() { received <- r.ReceivePackets(replies) }()
	for _, addr := range []netip.AddrPort{ru, foreign} {
		if err := s.SendPacket(nil, addr); err != nil {
			t.Fatal(err)
		}
	}
	want := map[netip.AddrPort]string{ru: "direct", foreign: "tunnel"}
	for len(want) > 0 {
		select {
		case got := <-replies:
			if want[got.addr] != got.label {
				t.Fatalf("unexpected UDP reply: %#v", got)
			}
			delete(want, got.addr)
		case <-time.After(time.Second):
			t.Fatal("timeout receiving UDP reply")
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-received:
		if !errors.Is(err, packetrelay.ErrClosed) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("receiver did not stop")
	}
}
