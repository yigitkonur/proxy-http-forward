// Package proxy owns the forward proxy and its optional metrics listener.
package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/valyala/fasthttp"
	"go.uber.org/zap"

	"github.com/yigitkonur/proxy-http-forward/pkg/config"
	"github.com/yigitkonur/proxy-http-forward/pkg/handler"
	"github.com/yigitkonur/proxy-http-forward/pkg/metrics"
	"github.com/yigitkonur/proxy-http-forward/pkg/pool"
)

// ShutdownTimeout is the drain budget for signals and listener failures.
const ShutdownTimeout = 30 * time.Second

// Server is single-use. A failed bind starts neither service.
type Server struct {
	config                  config.Config
	logger                  *zap.SugaredLogger
	mu                      sync.Mutex
	server                  *fasthttp.Server
	metricsServer           *metrics.Server
	handler                 *handler.Handler
	pool                    *pool.Pool
	clients                 sync.Map
	address, metricsAddress string
	stopping                bool
	stopped                 chan struct{}
	stopErr                 error
}

func New(cfg *config.Config, logger *zap.SugaredLogger) *Server {
	return &Server{config: *cfg, logger: logger, stopped: make(chan struct{})}
}

// Addresses returns the actual bound addresses, including ephemeral ports.
// Empty means the corresponding listener has not started.
func (s *Server) Addresses() (string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.address, s.metricsAddress
}

// Start blocks until both serving loops exit.
func (s *Server) Start() error {
	results := make(chan error, 2)
	count, err := s.start(results)
	if err != nil {
		return err
	}
	return s.waitForServers(results, count, ShutdownTimeout)
}

func (s *Server) waitForServers(results <-chan error, count int, timeout time.Duration) error {
	var serveErr error
	for range count {
		if err := <-results; err != nil && !errors.Is(err, http.ErrServerClosed) {
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			serveErr = errors.Join(serveErr, err, s.ShutdownWithContext(ctx))
			cancel()
		}
	}
	return serveErr
}

// Signal only once Serve has registered its listener. Otherwise shutdown
// racing startup could return before fasthttp begins accepting connections.
type readyListener struct {
	net.Listener
	ready chan struct{}
}

func (ln *readyListener) Accept() (net.Conn, error) {
	if ln.ready != nil {
		close(ln.ready)
		ln.ready = nil
	}
	return ln.Listener.Accept()
}

func (s *Server) start(results chan<- error) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping {
		return 0, nil
	}
	if s.server != nil {
		return 0, errors.New("proxy already started")
	}
	cfg := s.config
	if err := cfg.Validate(); err != nil {
		return 0, err
	}
	ln, err := net.Listen("tcp", cfg.Server.Address)
	if err != nil {
		return 0, fmt.Errorf("listen proxy: %w", err)
	}
	var ml net.Listener
	if cfg.Metrics.Enabled {
		ml, err = net.Listen("tcp", cfg.Metrics.Address)
		if err != nil {
			ln.Close()
			return 0, fmt.Errorf("listen metrics: %w", err)
		}
	}
	m := metrics.New()
	s.pool = pool.NewForListener(cfg.Proxy, ln.Addr().(*net.TCPAddr))
	s.handler = handler.NewWithIdleTimeout(s.pool, m, s.logger, cfg.Proxy, cfg.Server.IdleTimeout)
	s.server = &fasthttp.Server{
		Handler:                      s.handler.HandleRequest,
		Name:                         "proxy-http-forward",
		ReadTimeout:                  cfg.Server.ReadTimeout,
		WriteTimeout:                 cfg.Server.WriteTimeout,
		IdleTimeout:                  cfg.Server.IdleTimeout,
		MaxConnsPerIP:                cfg.Server.MaxConnsPerIP,
		MaxRequestsPerConn:           cfg.Server.MaxRequestsPerConn,
		TCPKeepalive:                 true,
		TCPKeepalivePeriod:           time.Minute,
		NoDefaultServerHeader:        true,
		NoDefaultDate:                true,
		CloseOnShutdown:              true,
		StreamRequestBody:            true,
		DisablePreParseMultipartForm: true,
		ConnState: func(c net.Conn, state fasthttp.ConnState) {
			switch state {
			case fasthttp.StateNew:
				s.clients.Store(c, struct{}{})
			case fasthttp.StateClosed, fasthttp.StateHijacked:
				s.clients.Delete(c)
			}
		},
	}
	count := 1
	if ml != nil {
		s.metricsServer = m.Server(cfg.Metrics)
		s.metricsAddress = ml.Addr().String()
		go func() { results <- s.metricsServer.Serve(ml) }()
		count++
	}
	ready := make(chan struct{})
	go func() { results <- s.server.Serve(&readyListener{Listener: ln, ready: ready}) }()
	<-ready
	s.address = ln.Addr().String()
	s.logger.Infow("proxy started", "address", s.address, "metrics", s.metricsAddress)
	return count, nil
}

func (s *Server) Shutdown() error {
	return s.ShutdownWithContext(context.Background())
}

// ShutdownWithContext stops tunnels and drains HTTP until the shared deadline.
// On expiry, close both sides of outstanding requests to unblock I/O.
func (s *Server) ShutdownWithContext(ctx context.Context) error {
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		select {
		case <-s.stopped:
			return s.stopErr
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.stopping = true
	s.mu.Unlock()
	defer close(s.stopped)
	if s.server == nil {
		return nil
	}
	metricsDone := make(chan error, 1)
	if s.metricsServer != nil {
		go func() { metricsDone <- s.metricsServer.ShutdownWithContext(ctx) }()
	} else {
		metricsDone <- nil
	}
	s.handler.CloseTunnels()
	err := s.server.ShutdownWithContext(ctx)
	if err != nil {
		s.clients.Range(func(key, value any) bool { key.(net.Conn).Close(); return true })
	}
	s.pool.Close()
	s.stopErr = errors.Join(err, <-metricsDone)
	return s.stopErr
}
