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
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.getoutline.org/sdk/network/dnsintercept"
	"golang.getoutline.org/sdk/network/packetrelay"
	"golang.getoutline.org/sdk/transport"
	"localhost/client/go/outline/configregistry"
	"localhost/client/go/outline/iptable"
)

const (
	ruZoneURL     = "https://www.ipdeny.com/ipblocks/data/aggregated/ru-aggregated.zone"
	ruZoneLimit   = 512 * 1024
	ruZoneRefresh = 24 * time.Hour
)

var (
	vpnDNS = netip.MustParseAddrPort("169.254.113.53:53")
	ruDNS  = netip.MustParseAddrPort("77.88.8.8:53")
)

//go:embed ru_ipv4_fallback.zone
var fallbackRUZone []byte

var fallbackRUTable = sync.OnceValues(func() (iptable.IPTable[bool], error) {
	return parseRUZone(fallbackRUZone)
})

type ruRouting struct {
	table     atomic.Value // iptable.IPTable[bool], immutable once published
	cachedAt  time.Time
	cache     string
	direct    transport.StreamDialer
	viaTunnel transport.StreamDialer
}

func newRURouting(dataDir string, direct, viaTunnel transport.StreamDialer) *ruRouting {
	r := &ruRouting{direct: direct, viaTunnel: viaTunnel}
	if dataDir != "" {
		r.cache = filepath.Join(dataDir, "ru-ipv4.zone")
		if info, err := os.Stat(r.cache); err == nil && info.Size() <= ruZoneLimit {
			if data, err := os.ReadFile(r.cache); err == nil {
				if table, err := parseRUZone(data); err == nil {
					r.table.Store(table)
					r.cachedAt = info.ModTime()
					return r
				}
			}
		}
	}
	if table, err := fallbackRUTable(); err == nil {
		r.table.Store(table)
	} else {
		slog.Warn("Could not load bundled Russian network prefixes", "err", err)
	}
	return r
}

func parseRUZone(data []byte) (iptable.IPTable[bool], error) {
	table := iptable.NewIPTable[bool]()
	seen := make(map[netip.Prefix]struct{})
	shared := netip.MustParsePrefix("100.64.0.0/10")
	for _, line := range strings.Split(string(data), "\n") {
		text := strings.TrimSpace(line)
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		prefix, err := netip.ParsePrefix(text)
		ip := prefix.Addr()
		if err != nil || !ip.Is4() || prefix.Bits() < 8 || prefix != prefix.Masked() || !ip.IsGlobalUnicast() || ip.IsPrivate() || shared.Overlaps(prefix) {
			return nil, fmt.Errorf("invalid public IPv4 prefix in RU zone")
		}
		seen[prefix] = struct{}{}
		_ = table.AddPrefix(prefix, true)
	}
	if len(seen) < 100 {
		return nil, errors.New("RU zone contains too few distinct prefixes")
	}
	return table, nil
}

func (r *ruRouting) contains(ip netip.Addr) bool {
	table, ok := r.table.Load().(iptable.IPTable[bool])
	return ok && ip.Is4() && table.Lookup(ip)
}

func (r *ruRouting) refresh(ctx context.Context) {
	tr := &http.Transport{DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
		return r.viaTunnel.DialStream(ctx, addr)
	}}
	defer tr.CloseIdleConnections()
	client := &http.Client{
		Transport:     tr,
		Timeout:       8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	delay := time.Until(r.cachedAt.Add(ruZoneRefresh))
	timer := time.NewTimer(max(0, delay))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		delay = ruZoneRefresh
		if err := r.download(ctx, client); err != nil && ctx.Err() == nil {
			slog.Warn("Could not refresh Russian network prefixes", "err", err)
			delay = 15 * time.Minute
		}
		timer.Reset(delay)
	}
}

func (r *ruRouting) download(ctx context.Context, client *http.Client) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ruZoneURL, nil)
	if err != nil {
		return err
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("RU zone HTTP status %d", res.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, ruZoneLimit+1))
	if err != nil {
		return err
	}
	if len(data) > ruZoneLimit {
		return errors.New("RU zone is too large")
	}
	table, err := parseRUZone(data)
	if err != nil {
		return err
	}
	r.table.Store(table)
	if r.cache != "" {
		return cacheRUZone(r.cache, data)
	}
	return nil
}

func cacheRUZone(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "ru-ipv4-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (r *ruRouting) wrap(client *Client, directPL transport.PacketListener) error {
	directPackets, err := packetrelay.NewPacketRelayFromPacketListener(directPL, 30*time.Second)
	if err != nil {
		return err
	}
	dnsPackets, err := packetrelay.NewPacketRelayFromPacketListener(directPL, 5*time.Second)
	if err != nil {
		return err
	}
	localPackets := dnsintercept.NewInterceptDNSPacketRelay(dnsPackets, directPackets, vpnDNS, ruDNS)

	tunnel := *client.sd
	client.sd = &configregistry.Dialer[transport.StreamConn]{
		ConnectionProviderInfo: tunnel.ConnectionProviderInfo,
		Dial: func(ctx context.Context, address string) (transport.StreamConn, error) {
			dst, err := netip.ParseAddrPort(address)
			if err == nil {
				dst = netip.AddrPortFrom(dst.Addr().Unmap(), dst.Port())
				if dst == vpnDNS {
					return newSplitDNSStream(ctx, tunnel.Dial, r.direct.DialStream), nil
				}
				if dst.Port() != 53 && r.contains(dst.Addr()) {
					return r.direct.DialStream(ctx, address)
				}
			}
			return tunnel.Dial(ctx, address)
		},
	}
	packets := *client.pr
	client.pr = &configregistry.PacketRelay{
		ConnectionProviderInfo: packets.ConnectionProviderInfo,
		NotifyNetworkChanged:   packets.NotifyNetworkChanged,
		PacketRelay: &splitPacketRelay{tunnel: packets.PacketRelay, direct: localPackets,
			useDirect: func(payload []byte, destination netip.AddrPort) bool {
				dst := netip.AddrPortFrom(destination.Addr().Unmap(), destination.Port())
				if dst == vpnDNS {
					return isRussianDNSQuestion(payload)
				}
				return dst.Port() != 53 && r.contains(dst.Addr())
			},
		},
	}
	return nil
}
