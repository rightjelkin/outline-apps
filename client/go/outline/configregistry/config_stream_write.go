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
	"context"
	"errors"
	"fmt"

	"golang.getoutline.org/sdk/transport"
	"golang.getoutline.org/sdk/transport/split"
	"localhost/client/go/configyaml"
)

// streamWriteModifier configures a bounded change to the initial bytes sent on
// a stream. Subsequent writes pass through the same dialer.
type streamWriteModifier struct {
	Bytes  int
	Dialer any
}

func newStreamWriteModifierSubParser(
	parseDialer configyaml.ParseFunc[*Dialer[transport.StreamConn]],
	wrap func(transport.StreamDialer, int) (transport.StreamDialer, error),
) func(context.Context, map[string]any) (*Dialer[transport.StreamConn], error) {
	return func(ctx context.Context, input map[string]any) (*Dialer[transport.StreamConn], error) {
		var config streamWriteModifier
		if err := configyaml.MapToAny(input, &config); err != nil {
			return nil, fmt.Errorf("invalid stream write modifier: %w", err)
		}
		// A TLS plaintext record carries at most 16 KiB.
		if config.Bytes < 1 || config.Bytes >= 16384 {
			return nil, errors.New("bytes must be between 1 and 16383")
		}
		base, err := parseDialer(ctx, config.Dialer)
		if err != nil {
			return nil, fmt.Errorf("failed to parse nested dialer: %w", err)
		}
		if base == nil {
			return nil, errors.New("stream write modifier requires a base dialer")
		}
		modified, err := wrap(transport.FuncStreamDialer(base.Dial), config.Bytes)
		if err != nil {
			return nil, err
		}
		return &Dialer[transport.StreamConn]{
			ConnectionProviderInfo: base.ConnectionProviderInfo,
			Dial:                   modified.DialStream,
		}, nil
	}
}

func splitFirstWrite(base transport.StreamDialer, n int) (transport.StreamDialer, error) {
	return transport.FuncStreamDialer(func(ctx context.Context, address string) (transport.StreamConn, error) {
		conn, err := base.DialStream(ctx, address)
		if err != nil {
			return nil, err
		}
		// Iterators are consumed by writes. Each connection gets its own.
		writer := split.NewWriter(conn, split.NewFixedSplitIterator(int64(n)))
		return transport.WrapConn(conn, conn, writer), nil
	}), nil
}
