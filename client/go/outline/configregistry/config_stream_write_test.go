// Copyright 2025 The Outline Authors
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

package configregistry

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.getoutline.org/sdk/transport"
	"localhost/client/go/configyaml"
)

type recordedStream struct {
	transport.StreamConn
	writes [][]byte
}

func (s *recordedStream) Write(data []byte) (int, error) {
	s.writes = append(s.writes, bytes.Clone(data))
	return len(data), nil
}

func (s *recordedStream) Read([]byte) (int, error) { return 0, io.EOF }

func TestSplitRestartsForEachConnection(t *testing.T) {
	var streams []*recordedStream
	direct := transport.FuncStreamDialer(func(context.Context, string) (transport.StreamConn, error) {
		stream := &recordedStream{}
		streams = append(streams, stream)
		return stream, nil
	})
	provider := NewDefaultTransportProvider(direct, nil)
	node, err := configyaml.ParseConfigYAML(`
$type: tcpudp
tcp:
  $type: split
  bytes: 4
`)
	require.NoError(t, err)
	pair, err := provider.Parse(context.Background(), node)
	require.NoError(t, err)
	require.Equal(t, ConnTypeDirect, pair.StreamDialer.ConnType)

	for range 2 {
		conn, err := pair.DialStream(context.Background(), "example.com:443")
		require.NoError(t, err)
		n, err := conn.Write([]byte("first write"))
		require.NoError(t, err)
		require.Equal(t, len("first write"), n)
		_, err = conn.Write([]byte("next write"))
		require.NoError(t, err)
	}
	for _, stream := range streams {
		require.Equal(t, [][]byte{[]byte("firs"), []byte("t write"), []byte("next write")}, stream.writes)
	}
}

func TestTLSFragmentChangesFirstClientHelloRecord(t *testing.T) {
	stream := &recordedStream{}
	direct := transport.FuncStreamDialer(func(context.Context, string) (transport.StreamConn, error) {
		return stream, nil
	})
	provider := NewDefaultTransportProvider(direct, nil)
	node, err := configyaml.ParseConfigYAML(`
$type: tcpudp
tcp: {$type: tlsfrag, bytes: 64}
`)
	require.NoError(t, err)
	pair, err := provider.Parse(context.Background(), node)
	require.NoError(t, err)
	conn, err := pair.DialStream(context.Background(), "example.com:443")
	require.NoError(t, err)

	// A real Go TLS ClientHello is sent. The test stream closes without a reply.
	client := tls.Client(conn, &tls.Config{ServerName: "example.com"})
	require.ErrorIs(t, client.Handshake(), io.EOF)
	records := bytes.Join(stream.writes, nil)
	require.Greater(t, len(records), 74)
	require.Equal(t, byte(22), records[0]) // TLS Handshake
	require.Equal(t, uint16(64), binary.BigEndian.Uint16(records[3:5]))
	require.Equal(t, byte(1), records[5]) // ClientHello
	require.Equal(t, byte(22), records[69])
	require.Len(t, records, 74+int(binary.BigEndian.Uint16(records[72:74])))
}

func TestWebsocketWithNestedWriteModifiersKeepsTunnelMetadata(t *testing.T) {
	node, err := configyaml.ParseConfigYAML(`
$type: tcpudp
tcp: &connection
  $type: shadowsocks
  cipher: chacha20-ietf-poly1305
  secret: test-password
  endpoint:
    $type: websocket
    url: wss://outline.example.com:2443/test
    endpoint:
      $type: dial
      address: outline.example.com:2443
      dialer:
        $type: tlsfrag
        bytes: 64
        dialer:
          $type: split
          bytes: 1
udp: *connection
`)
	require.NoError(t, err)
	pair, err := newTestTransportProvider().Parse(context.Background(), node)
	require.NoError(t, err)
	require.Equal(t, ConnTypeTunneled, pair.StreamDialer.ConnType)
	require.Equal(t, ConnTypeTunneled, pair.PacketRelay.ConnType)
	require.Equal(t, "outline.example.com:2443", pair.StreamDialer.FirstHop)
	require.Equal(t, "outline.example.com:2443", pair.PacketRelay.FirstHop)
}

func TestStreamWriteModifiersRejectInvalidSize(t *testing.T) {
	for _, kind := range []string{"split", "tlsfrag"} {
		for _, size := range []int{0, -1, 16384} {
			t.Run(fmt.Sprintf("%s/%d", kind, size), func(t *testing.T) {
				node, err := configyaml.ParseConfigYAML(fmt.Sprintf("$type: tcpudp\ntcp: {$type: %s, bytes: %d}", kind, size))
				require.NoError(t, err)
				_, err = newTestTransportProvider().Parse(context.Background(), node)
				require.ErrorContains(t, err, "bytes must be between 1 and 16383")
			})
		}
	}
}
