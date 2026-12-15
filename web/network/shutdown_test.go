package network

import (
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

func TestShutdownHTTPDrainsActiveRequest(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	entered := make(chan struct{})
	release := make(chan struct{})
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release
		_, _ = io.WriteString(w, "drained")
	})}
	go server.Serve(listener)

	body := make(chan string, 1)
	go func() {
		client := &http.Client{Timeout: 5 * time.Second}
		response, err := client.Get("http://" + listener.Addr().String())
		if err != nil {
			body <- err.Error()
			return
		}
		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		if err != nil {
			body <- err.Error()
			return
		}
		body <- string(data)
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("request did not reach handler")
	}

	shutdownStarted := make(chan struct{})
	server.RegisterOnShutdown(func() { close(shutdownStarted) })
	stopped := make(chan error, 1)
	go func() { stopped <- ShutdownHTTP(server, listener) }()
	select {
	case <-shutdownStarted:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("HTTP shutdown did not start")
	}
	select {
	case err := <-stopped:
		close(release)
		t.Fatalf("shutdown returned with an active request: %v", err)
	default:
		close(release)
	}
	if got := <-body; got != "drained" {
		t.Fatalf("active response = %q", got)
	}
	if err := <-stopped; err != nil {
		t.Fatalf("shutdown failed: %v", err)
	}
}
