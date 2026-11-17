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
	"errors"
	"net/netip"
	"sync"

	"golang.getoutline.org/sdk/network/packetrelay"
)

type splitPacketRelay struct {
	tunnel    packetrelay.PacketRelay
	direct    packetrelay.PacketRelay
	useDirect func([]byte, netip.AddrPort) bool
}

func (r *splitPacketRelay) NewAssociation() (packetrelay.PacketSender, packetrelay.PacketReceiver, error) {
	a := &splitPacketAssociation{
		relay: r, ready: make(chan struct{}), done: make(chan struct{}),
	}
	return a, a, nil
}

type packetBranch struct {
	sender   packetrelay.PacketSender
	receiver packetrelay.PacketReceiver
}

type splitPacketAssociation struct {
	relay          *splitPacketRelay
	mu             sync.Mutex
	tunnel, direct *packetBranch
	closed         bool
	handler        packetrelay.PacketHandler
	ready, done    chan struct{}
}

func (a *splitPacketAssociation) SendPacket(p []byte, dest netip.AddrPort) error {
	direct := a.relay.useDirect(p, dest)
	branch, err := a.branch(direct)
	if err != nil {
		return err
	}
	return branch.sender.SendPacket(p, dest)
}

func (a *splitPacketAssociation) branch(direct bool) (*packetBranch, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil, packetrelay.ErrClosed
	}
	slot, relay := &a.tunnel, a.relay.tunnel
	if direct {
		slot, relay = &a.direct, a.relay.direct
	}
	if *slot == nil {
		sender, receiver, err := relay.NewAssociation()
		if err != nil {
			if a.tunnel == nil && a.direct == nil {
				a.closed = true
				close(a.done)
			}
			return nil, err
		}
		*slot = &packetBranch{sender, receiver}
		go a.receive(slot, *slot)
	}
	return *slot, nil
}

func (a *splitPacketAssociation) receive(slot **packetBranch, branch *packetBranch) {
	select {
	case <-a.ready:
		_ = branch.receiver.ReceivePackets(a.handler)
	case <-a.done:
	}
	_ = branch.sender.Close()
	a.mu.Lock()
	defer a.mu.Unlock()
	*slot = nil
	if !a.closed && a.tunnel == nil && a.direct == nil {
		a.closed = true
		close(a.done)
	}
}

func (a *splitPacketAssociation) ReceivePackets(handler packetrelay.PacketHandler) error {
	a.mu.Lock()
	if a.handler == nil {
		a.handler = handler
		close(a.ready)
	}
	a.mu.Unlock()
	<-a.done
	return packetrelay.ErrClosed
}

func (a *splitPacketAssociation) Close() error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return packetrelay.ErrClosed
	}
	a.closed = true
	close(a.done)
	tunnel, direct := a.tunnel, a.direct
	a.mu.Unlock()
	var err error
	for _, branch := range []*packetBranch{tunnel, direct} {
		if branch != nil {
			if closeErr := branch.sender.Close(); !errors.Is(closeErr, packetrelay.ErrClosed) {
				err = errors.Join(err, closeErr)
			}
		}
	}
	return err
}
