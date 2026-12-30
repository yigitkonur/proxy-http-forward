package test

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yigitkonur/proxy-http-forward/pkg/config"
	"github.com/yigitkonur/proxy-http-forward/pkg/proxy"
)

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	return ln
}

type running struct {
	*proxy.Server
	addr, metrics string
	client        *http.Client
}

func launch(t *testing.T, options ...func(*config.Config)) running {
	t.Helper()
	addr, metrics := "127.0.0.1:0", "127.0.0.1:0"
	cfg := &config.Config{
		Server:  config.ServerConfig{Address: addr, ReadTimeout: 3 * time.Second, WriteTimeout: 3 * time.Second, IdleTimeout: time.Second, MaxConnsPerIP: 8},
		Proxy:   config.ProxyConfig{DialTimeout: time.Second, ResponseTimeout: time.Second, MaxIdleConns: 8},
		Metrics: config.MetricsConfig{Address: metrics, Enabled: true, Path: "/numbers"},
	}
	for _, option := range options {
		option(cfg)
	}
	s := proxy.New(cfg, zap.NewNop().Sugar())
	done := make(chan error, 1)
	go func() { done <- s.Start() }()
	require.Eventually(t, func() bool {
		a, b := s.Addresses()
		return a != "" && b != ""
	}, time.Second, 5*time.Millisecond)
	addr, metrics = s.Addresses()
	tr := &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: addr})}
	t.Cleanup(func() {
		tr.CloseIdleConnections()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		require.NoError(t, s.ShutdownWithContext(ctx))
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-ctx.Done():
			t.Fatal("Start did not exit")
		}
	})
	return running{s, addr, metrics, &http.Client{Transport: tr, Timeout: 3 * time.Second}}
}

func (s running) dial(t *testing.T, request string) (*net.TCPConn, *bufio.Reader, int) {
	t.Helper()
	c, err := net.DialTimeout("tcp", s.addr, time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	require.NoError(t, c.SetDeadline(time.Now().Add(3*time.Second)))
	_, err = io.WriteString(c, request)
	require.NoError(t, err)
	r := bufio.NewReader(c)
	res, err := http.ReadResponse(r, nil)
	require.NoError(t, err)
	return c.(*net.TCPConn), r, res.StatusCode
}

func (s running) scrape() string {
	client := http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	res, err := client.Get("http://" + s.metrics + "/numbers")
	if err != nil {
		return ""
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return string(b)
}

func TestTargets(t *testing.T) {
	s := launch(t)
	for _, target := range []string{"GET /", "GET http://" + s.addr + "/", "CONNECT " + s.addr} {
		c, _, code := s.dial(t, target+" HTTP/1.1\r\nHost: "+s.addr+"\r\n\r\n")
		c.Close()
		require.Equal(t, 400, code, target)
	}
}

func TestForward(t *testing.T) {
	got := make(chan *http.Request, 1)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r
		w.Header().Set("Connection", "X-Response")
		w.Header().Set("X-Response", "internal")
		w.Header().Set("X-Public", "kept")
		w.WriteHeader(201)
	}))
	defer origin.Close()
	s := launch(t)
	c, _, status := s.dial(t, "CUSTOM "+origin.URL+"/a%2Fb?q=1 HTTP/1.1\r\n"+
		"Host: "+s.addr+"\r\n"+
		"proxy-authorization: synthetic\r\nProxy-Connection: keep-alive\r\n"+
		"Connection: X-Local, x-more\r\nConnection: X-Second\r\n"+
		"X-Local: internal\r\nX-More: internal\r\nX-Second: internal\r\n"+
		"X-Forwarded-For: first\r\nX-Forwarded-For: second\r\n\r\n")
	c.Close()
	require.Equal(t, 201, status)
	req := <-got
	for _, key := range []string{"Proxy-Authorization", "Proxy-Connection", "X-Local", "X-More", "X-Second"} {
		if req.Header.Get(key) != "" {
			t.Errorf("upstream received %s", key)
		}
	}
	require.Equal(t, origin.Listener.Addr().String(), req.Host)
	require.Equal(t, "first, second, 127.0.0.1", req.Header.Get("X-Forwarded-For"))
	require.Equal(t, "/a%2Fb?q=1", req.RequestURI)
	res, err := s.client.Get(origin.URL)
	require.NoError(t, err)
	res.Body.Close()
	require.Empty(t, res.Header.Get("X-Response"))
	require.Equal(t, "kept", res.Header.Get("X-Public"))
	require.Contains(t, s.scrape(), `method="OTHER"`)
}

func TestStreaming(t *testing.T) {
	gate := make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			n, _ := io.Copy(io.Discard, r.Body)
			fmt.Fprint(w, n)
			return
		}
		fmt.Fprint(w, "first")
		w.(http.Flusher).Flush()
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
		fmt.Fprint(w, "second")
	}))
	defer origin.Close()
	defer close(gate)
	s := launch(t)
	t.Run("upload", func(t *testing.T) {
		data := bytes.Repeat([]byte("x"), 5<<20)
		for _, body := range []io.Reader{bytes.NewReader(data), io.LimitReader(bytes.NewReader(data), int64(len(data)))} {
			res, err := s.client.Post(origin.URL, "application/octet-stream", body)
			require.NoError(t, err)
			b, err := io.ReadAll(res.Body)
			res.Body.Close()
			require.NoError(t, err)
			require.Equal(t, "5242880", string(b))
		}
	})
	t.Run("early response", func(t *testing.T) {
		res, err := s.client.Get(origin.URL)
		require.NoError(t, err)
		defer res.Body.Close()
		b := make([]byte, 5)
		_, err = io.ReadFull(res.Body, b)
		require.NoError(t, err)
		require.Equal(t, "first", string(b))
	})
}

func TestTimeout(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer origin.Close()
	s := launch(t)
	res, err := s.client.Get(origin.URL)
	require.NoError(t, err)
	res.Body.Close()
	require.Equal(t, 504, res.StatusCode)
}

func (s running) connect(t *testing.T, addr, headers string) (*net.TCPConn, *bufio.Reader) {
	t.Helper()
	c, r, status := s.dial(t, "CONNECT "+addr+" HTTP/1.1\r\nHost: "+addr+"\r\n"+headers+"\r\n")
	require.Equal(t, 200, status)
	return c, r
}

func TestTunnels(t *testing.T) {
	ln := listen(t)
	s := launch(t)
	require.Contains(t, s.scrape(), "proxy_tunnel_connections 0\n")
	// Warm up fasthttp's reusable worker before measuring the steady state.
	c, _, _ := s.dial(t, "GET / HTTP/1.1\r\nHost: "+s.addr+"\r\n\r\n")
	c.Close()
	baseline := runtime.NumGoroutine()
	t.Logf("before tunnels: %d goroutines", baseline)
	for i := 0; i < 100; i++ {
		c, r := s.connect(t, ln.Addr().String(), "")
		upstream, err := ln.Accept()
		require.NoError(t, err)
		require.NoError(t, upstream.SetDeadline(time.Now().Add(2*time.Second)))
		if i == 0 && !strings.Contains(s.scrape(), "proxy_tunnel_connections 1\n") {
			t.Error("missing active tunnel")
		}
		_, err = c.Write([]byte("ping"))
		require.NoError(t, err)
		require.NoError(t, c.CloseWrite())
		b, err := io.ReadAll(upstream)
		require.NoError(t, err)
		require.Equal(t, "ping", string(b))
		_, err = upstream.Write([]byte("pong"))
		require.NoError(t, err)
		upstream.Close()
		b, err = io.ReadAll(r)
		c.Close()
		require.NoError(t, err)
		require.Equal(t, "pong", string(b))
	}
	require.Eventually(t, func() bool {
		return strings.Contains(s.scrape(), "proxy_tunnel_connections 0\n") && strings.Contains(s.scrape(), "proxy_active_connections 0\n")
	}, 2*time.Second, 10*time.Millisecond)
	// Eventually runs the predicate in one extra goroutine.
	require.Eventually(t, func() bool { return runtime.NumGoroutine() <= baseline+1 }, 3*time.Second, 20*time.Millisecond)
	t.Logf("after tunnels: %d goroutines", runtime.NumGoroutine())
}

func TestTunnelClose(t *testing.T) {
	ln := listen(t)
	s := launch(t)
	c, _ := s.connect(t, ln.Addr().String(), "Connection: close\r\n")
	c.Close()
	upstream, err := ln.Accept()
	require.NoError(t, err)
	defer upstream.Close()
	require.NoError(t, upstream.SetReadDeadline(time.Now().Add(2*time.Second)))
	_, err = upstream.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
}

func TestShutdown(t *testing.T) {
	ln := listen(t)
	s := launch(t)
	other := launch(t)
	c, _ := s.connect(t, ln.Addr().String(), "")
	defer c.Close()
	upstream, err := ln.Accept()
	require.NoError(t, err)
	defer upstream.Close()
	require.Contains(t, s.scrape(), "proxy_tunnel_connections 1\n")
	require.Contains(t, other.scrape(), "proxy_tunnel_connections 0\n")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	require.NoError(t, s.ShutdownWithContext(ctx))
	require.NoError(t, upstream.SetReadDeadline(time.Now().Add(time.Second)))
	for _, conn := range []net.Conn{upstream, c} {
		_, err = conn.Read(make([]byte, 1))
		require.ErrorIs(t, err, io.EOF)
	}
	for _, at := range []string{s.addr, s.metrics} {
		bound, err := net.Listen("tcp", at)
		require.NoError(t, err)
		bound.Close()
	}
	require.Contains(t, other.scrape(), "proxy_tunnel_connections 0\n")
}

func TestIdleTunnel(t *testing.T) {
	ln := listen(t)
	s := launch(t, func(cfg *config.Config) { cfg.Server.IdleTimeout = 150 * time.Millisecond })
	c, _ := s.connect(t, ln.Addr().String(), "")
	upstream, err := ln.Accept()
	require.NoError(t, err)
	defer upstream.Close()
	require.NoError(t, upstream.SetReadDeadline(time.Now().Add(2*time.Second)))
	for _, conn := range []net.Conn{c, upstream} {
		_, err = conn.Read(make([]byte, 1))
		require.ErrorIs(t, err, io.EOF)
	}
}

func TestBodyLimits(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/big" {
			fmt.Fprint(w, "12345")
			return
		}
		if r.URL.Path == "/stream" {
			w.(http.Flusher).Flush()
			fmt.Fprint(w, "12345")
			return
		}
		io.Copy(w, r.Body)
	}))
	defer origin.Close()
	s := launch(t, func(cfg *config.Config) { cfg.Proxy.MaxRequestBytes = 4; cfg.Proxy.MaxResponseBytes = 4 })
	for _, payload := range []string{"1234", "12345"} {
		for _, r := range []io.Reader{strings.NewReader(payload), io.LimitReader(strings.NewReader(payload), 5)} {
			res, err := s.client.Post(origin.URL, "text/plain", r)
			require.NoError(t, err)
			b, err := io.ReadAll(res.Body)
			res.Body.Close()
			require.NoError(t, err)
			if len(payload) == 4 {
				require.Equal(t, 200, res.StatusCode)
				require.Equal(t, payload, string(b))
			} else {
				require.Equal(t, 413, res.StatusCode)
			}
		}
	}
	res, err := s.client.Get(origin.URL + "/big")
	require.NoError(t, err)
	res.Body.Close()
	require.Equal(t, 502, res.StatusCode)
	res, err = s.client.Get(origin.URL + "/stream")
	require.NoError(t, err)
	b, err := io.ReadAll(res.Body)
	res.Body.Close()
	require.Error(t, err)
	require.LessOrEqual(t, len(b), 4)
}

func TestBindFailure(t *testing.T) {
	busy, available := listen(t), listen(t)
	addr := available.Addr().String()
	available.Close()
	cfg := &config.Config{Server: config.ServerConfig{Address: addr}, Proxy: config.ProxyConfig{DialTimeout: time.Second}, Metrics: config.MetricsConfig{Enabled: true, Address: busy.Addr().String()}}
	require.ErrorContains(t, proxy.New(cfg, zap.NewNop().Sugar()).Start(), "listen metrics")
	rebound, err := net.Listen("tcp", addr)
	require.NoError(t, err)
	rebound.Close()
	cfg.Server.Address = busy.Addr().String()
	cfg.Metrics.Enabled = false
	require.ErrorContains(t, proxy.New(cfg, zap.NewNop().Sugar()).Start(), "listen proxy")
}

func TestShutdownDeadline(t *testing.T) {
	entered := make(chan struct{})
	disconnected := make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-r.Context().Done()
		close(disconnected)
	}))
	defer origin.Close()
	cfg := &config.Config{Server: config.ServerConfig{Address: "127.0.0.1:0"}, Proxy: config.ProxyConfig{DialTimeout: time.Second, ResponseTimeout: 10 * time.Second}}
	s := proxy.New(cfg, zap.NewNop().Sugar())
	done := make(chan error, 1)
	go func() { done <- s.Start() }()
	require.Eventually(t, func() bool { addr, metrics := s.Addresses(); return addr != "" && metrics == "" }, time.Second, time.Millisecond)
	addr, _ := s.Addresses()
	c, err := net.DialTimeout("tcp", addr, time.Second)
	require.NoError(t, err)
	defer c.Close()
	_, err = fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: %s\r\n\r\n", origin.URL, addr)
	require.NoError(t, err)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("upstream request never started")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, s.ShutdownWithContext(ctx), context.DeadlineExceeded)
	select {
	case <-disconnected:
	case <-time.After(time.Second):
		t.Fatal("upstream request still active after deadline")
	}
	require.NoError(t, c.SetReadDeadline(time.Now().Add(time.Second)))
	_, err = c.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("listener still active")
	}
}

func TestDialTimeout(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected request after expired dial budget") }))
	defer origin.Close()
	s := launch(t, func(cfg *config.Config) { cfg.Proxy.DialTimeout = time.Nanosecond })
	res, err := s.client.Get(origin.URL)
	require.NoError(t, err)
	res.Body.Close()
	require.Equal(t, 504, res.StatusCode)
	addr := origin.Listener.Addr().String()
	c, _, code := s.dial(t, "CONNECT "+addr+" HTTP/1.1\r\nHost: "+addr+"\r\n\r\n")
	c.Close()
	require.Equal(t, 504, code)
}

func TestDrainHTTP(t *testing.T) {
	release := make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "one")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		fmt.Fprint(w, "two")
	}))
	defer origin.Close()
	s := launch(t, func(cfg *config.Config) { cfg.Proxy.ResponseTimeout = 4 * time.Second })
	res, err := s.client.Get(origin.URL)
	require.NoError(t, err)
	defer res.Body.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.ShutdownWithContext(ctx) }()
	require.Eventually(t, func() bool {
		conn, err := net.DialTimeout("tcp", s.addr, 100*time.Millisecond)
		if err != nil {
			return true
		}
		conn.Close()
		return false
	}, time.Second, 10*time.Millisecond)
	close(release)
	data, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.Equal(t, "onetwo", string(data))
	require.NoError(t, <-done)
}

func TestUploadProgress(t *testing.T) {
	// The client waits for the origin to see the first chunk before sending
	// the rest. A buffering proxy deadlocks here until the client times out.
	first := make(chan string, 1)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := make([]byte, 4)
		if _, err := io.ReadFull(r.Body, chunk); err != nil {
			return
		}
		first <- string(chunk)
		io.Copy(w, r.Body)
	}))
	defer origin.Close()
	s := launch(t)
	c, err := net.DialTimeout("tcp", s.addr, time.Second)
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, c.SetDeadline(time.Now().Add(3*time.Second)))
	_, err = fmt.Fprintf(c, "POST %s/ HTTP/1.1\r\nHost: %s\r\nTransfer-Encoding: chunked\r\n\r\n4\r\nping\r\n", origin.URL, s.addr)
	require.NoError(t, err)
	select {
	case data := <-first:
		require.Equal(t, "ping", data)
	case <-time.After(time.Second):
		t.Fatal("first upload chunk held back")
	}
	_, err = io.WriteString(c, "4\r\npong\r\n0\r\n\r\n")
	require.NoError(t, err)
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	require.NoError(t, err)
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.Equal(t, "pong", string(b))
	require.Contains(t, s.scrape(), `proxy_bytes_received_total{type="http"} 8`)
}

func TestHeadAndRedirect(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "HEAD" {
			w.Header().Set("Content-Length", "42")
			return
		}
		w.Header().Set("Location", "/next")
		w.WriteHeader(http.StatusFound)
	}))
	defer origin.Close()
	s := launch(t)
	res, err := s.client.Head(origin.URL)
	require.NoError(t, err)
	res.Body.Close()
	require.Equal(t, int64(42), res.ContentLength)
	s.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err = s.client.Get(origin.URL)
	require.NoError(t, err)
	res.Body.Close()
	require.Equal(t, 302, res.StatusCode)
	require.Equal(t, "/next", res.Header.Get("Location"))
}
