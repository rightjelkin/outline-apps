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
	"io"
	"net"
	"strings"
	"time"

	"golang.getoutline.org/sdk/transport"
	"golang.org/x/net/dns/dnsmessage"
	"localhost/client/go/outline/configregistry"
)

// Only an unambiguous Internet-class query for a Russian DNS suffix may go direct.
func isRussianDNSQuestion(query []byte) bool {
	var parser dnsmessage.Parser
	header, err := parser.Start(query)
	if err != nil || header.Response || header.OpCode != 0 {
		return false
	}
	question, err := parser.Question()
	if err != nil || question.Class != dnsmessage.ClassINET {
		return false
	}
	if _, err := parser.Question(); !errors.Is(err, dnsmessage.ErrSectionDone) {
		return false
	}
	name := strings.ToLower(strings.TrimSuffix(question.Name.String(), "."))
	dot := strings.LastIndexByte(name, '.')
	if dot < 1 {
		return false
	}
	switch name[dot+1:] {
	case "ru", "su", "xn--p1ai":
		return true
	}
	return false
}

// Two pipes preserve TCP half-closes while the resolver selects a path for each question.
type splitDNSStream struct {
	net.Conn
	writer net.Conn
}

func (s *splitDNSStream) Write(p []byte) (int, error)        { return s.writer.Write(p) }
func (s *splitDNSStream) CloseWrite() error                  { return s.writer.Close() }
func (s *splitDNSStream) CloseRead() error                   { return s.Conn.Close() }
func (s *splitDNSStream) Close() error                       { return errors.Join(s.CloseRead(), s.CloseWrite()) }
func (s *splitDNSStream) SetWriteDeadline(t time.Time) error { return s.writer.SetWriteDeadline(t) }
func (s *splitDNSStream) SetDeadline(t time.Time) error {
	return errors.Join(s.SetReadDeadline(t), s.SetWriteDeadline(t))
}

func newSplitDNSStream(ctx context.Context, tunnel, direct configregistry.DialFunc[transport.StreamConn]) transport.StreamConn {
	clientRead, resolverWrite := net.Pipe()
	resolverRead, clientWrite := net.Pipe()
	go func() {
		defer resolverRead.Close()
		defer resolverWrite.Close()
		for {
			_ = resolverRead.SetReadDeadline(time.Now().Add(30 * time.Second))
			request, err := readDNSFrame(resolverRead)
			if err != nil {
				return
			}
			dial, address := tunnel, vpnDNS.String()
			if isRussianDNSQuestion(request[2:]) {
				dial, address = direct, ruDNS.String()
			}
			response, err := exchangeDNSFrame(ctx, dial, address, request)
			if err != nil {
				return
			}
			_ = resolverWrite.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if _, err := resolverWrite.Write(response); err != nil {
				return
			}
		}
	}()
	return &splitDNSStream{Conn: clientRead, writer: clientWrite}
}

func readDNSFrame(r io.Reader) ([]byte, error) {
	var header [2]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, err
	}
	size := int(binary.BigEndian.Uint16(header[:]))
	if size < 12 {
		return nil, errors.New("short DNS message")
	}
	frame := make([]byte, 2+size)
	copy(frame, header[:])
	_, err := io.ReadFull(r, frame[2:])
	return frame, err
}

func exchangeDNSFrame(ctx context.Context, dial configregistry.DialFunc[transport.StreamConn], addr string, request []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := dial(ctx, addr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, err
	}
	if _, err := conn.Write(request); err != nil {
		return nil, err
	}
	return readDNSFrame(conn)
}
