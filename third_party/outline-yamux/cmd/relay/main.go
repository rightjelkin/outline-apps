// Copyright 2026 The Outline Fork Authors
// SPDX-License-Identifier: Apache-2.0
package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	mux "outline-failover/yamux"
	"syscall"
	"time"
)

func main() {
	file := flag.String("config", "", "configuration file")
	check := flag.Bool("check", false, "validate configuration and exit")
	flag.Parse()
	data, err := os.ReadFile(*file)
	if err != nil {
		log.Fatal("cannot read configuration")
	}
	var config mux.Config
	if err = json.Unmarshal(data, &config); err != nil {
		log.Fatal("invalid configuration")
	}
	if err = config.Validate(); err != nil {
		log.Fatal(err)
	}
	if *check {
		return
	}
	relay := &mux.Server{Config: config}
	server := &http.Server{Addr: config.Listen, Handler: relay, ReadHeaderTimeout: 5 * time.Second, MaxHeaderBytes: 8192}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-stop
		relay.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		server.Shutdown(ctx)
	}()
	log.Print("outline-yamux-v1 listening on loopback")
	if err = server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal("listener failed")
	}
}
