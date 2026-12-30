// Package pool owns the shared upstream client and dial policy.
package pool

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"syscall"
	"time"

	"github.com/valyala/fasthttp"

	"github.com/yigitkonur/proxy-http-forward/pkg/config"
)

// ErrSelfTarget indicates a connection back to this proxy.
var ErrSelfTarget = errors.New("target is the proxy listener")

type Pool struct {
	client *fasthttp.Client
	dialer net.Dialer
	ctx    context.Context
	cancel context.CancelFunc
}

func New(cfg config.ProxyConfig) *Pool { return NewForListener(cfg, nil) }

// NewForListener checks the actual IP selected by the resolver before connect.
// Comparing the request Host alone would miss aliases and wildcard binds.
func NewForListener(cfg config.ProxyConfig, listener *net.TCPAddr) *Pool {
	p := &Pool{dialer: net.Dialer{Timeout: cfg.DialTimeout}}
	p.ctx, p.cancel = context.WithCancel(context.Background())
	if listener != nil {
		local := listener.AddrPort()
		p.dialer.Control = func(_, addr string, _ syscall.RawConn) error {
			target, err := netip.ParseAddrPort(addr)
			if err != nil {
				return err
			}
			if target.Port() != local.Port() {
				return nil
			}
			ip := target.Addr().Unmap().WithZone("")
			bound := local.Addr().Unmap().WithZone("")
			if ip == bound || ip.IsUnspecified() {
				return ErrSelfTarget
			}
			if bound.IsUnspecified() {
				if ip.IsLoopback() {
					return ErrSelfTarget
				}
				addrs, err := net.InterfaceAddrs()
				if err != nil {
					return err
				}
				for _, a := range addrs {
					if prefix, err := netip.ParsePrefix(a.String()); err == nil && prefix.Addr().Unmap() == ip {
						return ErrSelfTarget
					}
				}
			}
			return nil
		}
	}
	p.client = &fasthttp.Client{
		MaxConnsPerHost:          cfg.MaxIdleConns,
		MaxIdleConnDuration:      5 * time.Minute,
		ReadTimeout:              cfg.ResponseTimeout,
		WriteTimeout:             cfg.ResponseTimeout,
		DialTimeout:              p.dialHTTP,
		NoDefaultUserAgentHeader: true,
		DisablePathNormalizing:   true,
	}
	return p
}

// Dial uses the same deadline and listener checks for CONNECT as for HTTP.
func (p *Pool) Dial(ctx context.Context, addr string) (net.Conn, error) {
	return p.dialer.DialContext(ctx, "tcp", addr)
}

func (p *Pool) dialHTTP(addr string, timeout time.Duration) (net.Conn, error) {
	ctx := p.ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	conn, err := p.Dial(ctx, addr)
	if err != nil {
		return nil, err
	}
	return &upstream{Conn: conn, stop: context.AfterFunc(p.ctx, func() { conn.Close() })}, nil
}

// A request may still be waiting for upstream headers at the shutdown deadline.
type upstream struct {
	net.Conn
	stop func() bool
}

func (c *upstream) Close() error {
	c.stop()
	return c.Conn.Close()
}

func (p *Pool) Close() {
	p.cancel()
	p.client.CloseIdleConnections()
}

// Get returns the shared, concurrency-safe client. Do not mutate its settings.
func (p *Pool) Get() *fasthttp.Client { return p.client }

// Put remains for compatibility. The shared client is never checked out.
func (p *Pool) Put(*fasthttp.Client) {}
func (p *Pool) Do(req *fasthttp.Request, resp *fasthttp.Response) error {
	return p.client.Do(req, resp)
}
func (p *Pool) DoTimeout(req *fasthttp.Request, resp *fasthttp.Response, timeout time.Duration) error {
	if timeout == 0 {
		return p.Do(req, resp)
	}
	return p.client.DoTimeout(req, resp, timeout)
}
