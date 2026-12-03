// Copyright 2026 The Outline Fork Authors
// SPDX-License-Identifier: Apache-2.0

// yamuxprobe tests an existing private YAML profile without logging its keys.
package main

import (
	"context"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"sync"
	"time"

	"localhost/client/go/outline"
)

type handler chan bool

func (h handler) HandlePacket(p []byte, _ netip.AddrPort) error {
	if len(p) > 12 && p[0] == 0xab && p[1] == 0xcd {
		select {
		case h <- true:
		default:
		}
	}
	return nil
}

func main() {
	profile := flag.String("profile", "", "private provider YAML file")
	enabled := flag.Bool("yamux", false, "use optional Yamux transport")
	count := flag.Int("requests", 8, "number of parallel HTTPS checks")
	wait := flag.Duration("recheck-after", 0, "wait then reuse the client (for service restart testing)")
	flag.Parse()
	data, err := os.ReadFile(*profile)
	if err != nil {
		fmt.Println("FAIL read profile")
		os.Exit(1)
	}
	result := (&outline.ClientConfig{Yamux: *enabled}).New("probe", string(data))
	if result.Error != nil {
		fmt.Println("FAIL parse profile")
		os.Exit(1)
	}
	client := result.Client
	if err = client.StartSession(); err != nil {
		fmt.Println("FAIL start session")
		os.Exit(1)
	}
	defer client.EndSession()
	check := func() bool {
		transport := &http.Transport{DialContext: func(ctx context.Context, _, address string) (net.Conn, error) { return client.DialStream(ctx, address) }, DisableKeepAlives: true}
		defer transport.CloseIdleConnections()
		httpClient := &http.Client{Transport: transport, Timeout: 20 * time.Second}
		var wg sync.WaitGroup
		results := make(chan bool, *count)
		for i := 0; i < *count; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r, e := httpClient.Get("https://api.ipify.org/")
				if e != nil {
					results <- false
					return
				}
				defer r.Body.Close()
				body, e := io.ReadAll(io.LimitReader(r.Body, 128))
				results <- e == nil && r.StatusCode == 200 && net.ParseIP(string(body)) != nil
			}()
		}
		wg.Wait()
		close(results)
		passed := 0
		for ok := range results {
			if ok {
				passed++
			}
		}
		fmt.Printf("yamux=%t HTTPS=%d/%d\n", *enabled, passed, *count)
		sender, receiver, e := client.NewAssociation()
		if e != nil {
			fmt.Println("UDP=false association")
			return false
		}
		defer sender.Close()
		received := make(handler, 1)
		go receiver.ReceivePackets(received)
		query, _ := hex.DecodeString("abcd01000001000000000000076578616d706c6503636f6d0000010001")
		e = sender.SendPacket(query, netip.MustParseAddrPort("1.1.1.1:53"))
		udp := false
		if e == nil {
			select {
			case <-received:
				udp = true
			case <-time.After(10 * time.Second):
			}
		}
		fmt.Printf("yamux=%t UDP-DNS=%t\n", *enabled, udp)
		return passed == *count && udp
	}
	ok := check()
	if *wait > 0 {
		fmt.Println("WAITING for recheck")
		time.Sleep(*wait)
		ok = check() && ok
	}
	if !ok {
		os.Exit(1)
	}
}
