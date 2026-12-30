// Package handler implements HTTP forwarding and CONNECT tunnelling.
package handler

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/valyala/fasthttp"
	"go.uber.org/zap"

	"github.com/yigitkonur/proxy-http-forward/pkg/config"
	"github.com/yigitkonur/proxy-http-forward/pkg/metrics"
	"github.com/yigitkonur/proxy-http-forward/pkg/pool"
)

type Handler struct {
	pool    *pool.Pool
	metrics *metrics.Metrics
	logger  *zap.SugaredLogger
	config  config.ProxyConfig
	idle    time.Duration
	tunnels context.Context
	cancel  context.CancelFunc
	mu      sync.Mutex
	active  sync.WaitGroup
}

func New(p *pool.Pool, m *metrics.Metrics, logger *zap.SugaredLogger, cfg config.ProxyConfig) *Handler {
	return NewWithIdleTimeout(p, m, logger, cfg, 2*time.Minute)
}

func NewWithIdleTimeout(p *pool.Pool, m *metrics.Metrics, logger *zap.SugaredLogger, cfg config.ProxyConfig, idle time.Duration) *Handler {
	ctx, cancel := context.WithCancel(context.Background())
	return &Handler{pool: p, metrics: m, logger: logger, config: cfg, idle: idle, tunnels: ctx, cancel: cancel}
}

// HandleRequest uses the request target, never the client-supplied Host, for routing.
func (h *Handler) HandleRequest(ctx *fasthttp.RequestCtx) {
	start := time.Now()
	method := string(ctx.Method())
	target := string(ctx.Request.Header.RequestURI())
	if method == fasthttp.MethodConnect {
		h.handleConnect(ctx, target, start)
		return
	}
	h.metrics.IncrementConnections()
	u, err := url.ParseRequestURI(target)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || strings.Contains(u.Host, ",") {
		h.fail(ctx, method, start, 400, "invalid_target")
		return
	}
	req := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(req)
	ctx.Request.Header.CopyTo(&req.Header)
	stripHopHeaders(&req.Header)
	req.Header.SetHost(u.Host)
	req.Header.Del("Expect") // fasthttp already handled 100-continue.
	chain := make([]string, 0, 2)
	for _, value := range req.Header.PeekAll("X-Forwarded-For") {
		chain = append(chain, string(value))
	}
	chain = append(chain, ctx.RemoteIP().String())
	req.Header.Del("X-Forwarded-For")
	req.Header.Set("X-Forwarded-For", strings.Join(chain, ", "))

	size := ctx.Request.Header.ContentLength()
	upload := bodyReader{limit: h.config.MaxRequestBytes}
	if upload.exceeds(int64(size)) {
		h.fail(ctx, method, start, 413, "request_too_large")
		return
	}
	if ctx.Request.IsBodyStream() {
		upload.src = ctx.Request.BodyStream()
		req.SetBodyStream(&upload, size)
	} else {
		body := ctx.Request.Body()
		upload.n = int64(len(body))
		req.SetBodyRaw(body)
	}
	resp := fasthttp.AcquireResponse()
	resp.StreamBody = true
	err = h.pool.DoTimeout(req, resp, h.config.ResponseTimeout)
	h.metrics.BytesReceived.WithLabelValues("http").Add(float64(upload.n))
	if err != nil {
		fasthttp.ReleaseResponse(resp)
		if upload.overflow {
			h.fail(ctx, method, start, 413, "request_too_large")
			return
		}
		h.fail(ctx, method, start, errorStatus(err), "upstream_request_failed")
		return
	}
	size = resp.Header.ContentLength()
	download := bodyReader{src: resp.BodyStream(), limit: h.config.MaxResponseBytes}
	if resp.IsBodyStream() && download.exceeds(int64(size)) {
		fasthttp.ReleaseResponse(resp)
		h.fail(ctx, method, start, 502, "response_too_large")
		return
	}
	status := resp.StatusCode()
	if !resp.IsBodyStream() {
		defer fasthttp.ReleaseResponse(resp)
		resp.CopyTo(&ctx.Response)
		stripHopHeaders(&ctx.Response.Header)
		h.finish(method, status, start, int64(len(resp.Body())))
		return
	}
	resp.Header.CopyTo(&ctx.Response.Header)
	stripHopHeaders(&ctx.Response.Header)
	// The server writes after HandleRequest returns. Keep the upstream response
	// alive through the last read, including when the downstream disconnects.
	ctx.Response.ImmediateHeaderFlush = true
	ctx.Response.SetBodyStream(&responseStream{
		bodyReader: download,
		resp:       resp,
		finish: func(n int64, err error) {
			if err != nil {
				h.metrics.RecordError("http", "response_stream_failed")
			}
			h.finish(method, status, start, n)
		},
	}, size)
}

func (h *Handler) finish(method string, status int, start time.Time, n int64) {
	h.logger.Debugw("HTTP request completed", "method", method, "status", status, "duration", time.Since(start))
	h.metrics.RecordRequest(method, strconv.Itoa(status), "http", time.Since(start).Seconds())
	h.metrics.BytesSent.WithLabelValues("http").Add(float64(n))
	h.metrics.DecrementConnections()
}

func (h *Handler) fail(ctx *fasthttp.RequestCtx, method string, start time.Time, status int, reason string) {
	ctx.Error(fasthttp.StatusMessage(status), status)
	ctx.SetConnectionClose()
	h.metrics.RecordError("http", reason)
	h.logger.Warnw("proxy request failed", "status", status, "reason", reason)
	h.finish(method, status, start, 0)
}

func errorStatus(err error) int {
	var ne net.Error
	switch {
	case errors.Is(err, pool.ErrSelfTarget):
		return 400
	case errors.Is(err, fasthttp.ErrTimeout) || errors.As(err, &ne) && ne.Timeout():
		return 504
	default:
		return 502
	}
}

// Both fasthttp parsers normalize field names. Collect tokens from every
// Connection field before deleting any of them. Stream writers own framing.
func stripHopHeaders(header interface {
	PeekAll(string) [][]byte
	Del(string)
}) {
	var names []string
	for _, line := range header.PeekAll("Connection") {
		for name := range strings.SplitSeq(string(line), ",") {
			names = append(names, strings.TrimSpace(name))
		}
	}
	for _, name := range names {
		if !strings.EqualFold(name, "Content-Length") {
			header.Del(name)
		}
	}
	for _, name := range []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "TE", "Trailer", "Trailers", "Transfer-Encoding", "Upgrade"} {
		header.Del(name)
	}
}

// bodyReader probes one byte past the configured limit without forwarding it.
// This distinguishes an exact-length chunked message from a truncated one.
type bodyReader struct {
	src      io.Reader
	limit, n int64
	overflow bool
}

func (b *bodyReader) exceeds(n int64) bool { return b.limit > 0 && n > b.limit }

func (b *bodyReader) Read(p []byte) (int, error) {
	if b.limit > 0 && int64(len(p)) > b.limit-b.n {
		p = p[:b.limit-b.n+1]
	}
	n, err := b.src.Read(p)
	if b.exceeds(b.n + int64(n)) {
		b.overflow = true
		n--
		err = fasthttp.ErrBodyTooLarge
	}
	b.n += int64(n)
	return n, err
}

type responseStream struct {
	bodyReader
	resp   *fasthttp.Response
	finish func(int64, error)
}

func (s *responseStream) CloseWithError(err error) error {
	defer fasthttp.ReleaseResponse(s.resp)
	s.finish(s.n, err)
	return s.src.(fasthttp.ReadCloserWithError).CloseWithError(err)
}
