package process

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"procctl/config"
)

func TestNetworkHealthProberTCPAndHTTP(t *testing.T) {
	prober := NewNetworkHealthProber()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Disabled 直接通过
	if err := prober.Probe(ctx, config.HealthSpec{Type: config.HealthDisabled}); err != nil {
		t.Fatalf("disabled probe failed: %v", err)
	}

	// HTTP 200 与非 2xx
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ok" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	if err := prober.Probe(ctx, config.HealthSpec{
		Type:    config.HealthTCP,
		Address: addr,
		Timeout: time.Second,
	}); err != nil {
		t.Fatalf("tcp probe failed: %v", err)
	}
	if err := prober.Probe(ctx, config.HealthSpec{
		Type:    config.HealthHTTP,
		Address: addr,
		Path:    "ok",
		Timeout: time.Second,
	}); err != nil {
		t.Fatalf("http /ok probe failed: %v", err)
	}
	if err := prober.Probe(ctx, config.HealthSpec{
		Type:    config.HealthHTTP,
		Address: addr,
		Path:    "/fail",
		Timeout: time.Second,
	}); err == nil {
		t.Fatal("expected http 503 probe failure")
	}
}

func TestNetworkHealthProberRejectsEmptyHostAndOversizedLine(t *testing.T) {
	prober := NewNetworkHealthProber()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := prober.Probe(ctx, config.HealthSpec{
		Type:    config.HealthHTTP,
		Address: ":8080",
		Path:    "/health",
		Timeout: time.Second,
	}); err == nil {
		t.Fatal("expected error for empty HTTP host")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		chunk := []byte(strings.Repeat("A", maxHealthResponseLineBytes+1024))
		_, _ = conn.Write(chunk)
	}()

	err = prober.Probe(ctx, config.HealthSpec{
		Type:    config.HealthHTTP,
		Address: ln.Addr().String(),
		Path:    "/health",
		Timeout: time.Second,
	})
	<-done
	if err == nil {
		t.Fatal("expected error for oversized HTTP status line")
	}
	if !strings.Contains(fmt.Sprint(err), "过长") {
		t.Fatalf("unexpected error for oversized line: %v", err)
	}
}
