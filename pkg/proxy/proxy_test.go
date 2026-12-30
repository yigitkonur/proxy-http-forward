package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yigitkonur/proxy-http-forward/pkg/config"
)

func TestListenerFailureBoundsDrain(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer origin.Close()

	s := New(&config.Config{
		Server: config.ServerConfig{Address: "127.0.0.1:0"},
		Proxy:  config.ProxyConfig{DialTimeout: time.Second},
	}, zap.NewNop().Sugar())
	results := make(chan error, 2)
	count, err := s.start(results)
	require.NoError(t, err)
	defer s.Shutdown()
	defer close(release)
	addr, _ := s.Addresses()
	c, err := net.DialTimeout("tcp", addr, time.Second)
	require.NoError(t, err)
	defer c.Close()
	_, err = fmt.Fprintf(c, "GET %s/ HTTP/1.1\r\nHost: %s\r\n\r\n", origin.URL, addr)
	require.NoError(t, err)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("upstream request did not start")
	}
	// Inject a failed sibling listener while the real proxy is waiting on headers.
	failure := errors.New("metrics listener failed")
	results <- failure
	done := make(chan error, 1)
	go func() { done <- s.waitForServers(results, count+1, 50*time.Millisecond) }()
	select {
	case err := <-done:
		require.ErrorIs(t, err, failure)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(time.Second):
		t.Fatal("listener failure left the drain blocked")
	}
}
