package handler

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/valyala/fasthttp"
)

// CloseTunnels prevents new dials, cancels pending ones and joins both pumps
// of every live tunnel. fasthttp stops tracking a connection after hijacking.
func (h *Handler) CloseTunnels() {
	h.mu.Lock()
	h.cancel()
	h.mu.Unlock()
	h.active.Wait()
}

func (h *Handler) handleConnect(ctx *fasthttp.RequestCtx, target string, start time.Time) {
	u, err := url.Parse("http://" + target)
	size := ctx.Request.Header.ContentLength()
	if err != nil || u.Hostname() == "" || u.User != nil || u.Host != target ||
		strings.HasSuffix(target, ":") || size > 0 || size == -1 {
		ctx.Error("Invalid CONNECT target", 400)
		ctx.SetConnectionClose()
		h.metrics.RecordError("tunnel", "invalid_target")
		h.metrics.RecordRequest("CONNECT", "400", "tunnel", time.Since(start).Seconds())
		return
	}
	if u.Port() == "" {
		target = net.JoinHostPort(u.Hostname(), "443")
	}
	// Dial only after ownership transfers. In particular, Connection: close and
	// a failed response write must never leave a pre-dialled socket behind.
	ctx.HijackSetNoResponse(true)
	ctx.Hijack(func(client net.Conn) {
		h.mu.Lock()
		if h.tunnels.Err() != nil {
			h.mu.Unlock()
			return
		}
		h.active.Add(1)
		h.mu.Unlock()
		defer h.active.Done()
		h.metrics.IncrementConnections()
		defer h.metrics.DecrementConnections()
		status := h.tunnel(client, target)
		h.metrics.RecordRequest("CONNECT", strconv.Itoa(status), "tunnel", time.Since(start).Seconds())
	})
}

func (h *Handler) tunnel(client net.Conn, target string) int {
	upstream, err := h.pool.Dial(h.tunnels, target)
	if err != nil {
		status := errorStatus(err)
		h.metrics.RecordError("tunnel", "dial_failed")
		client.SetWriteDeadline(time.Now().Add(time.Second))
		fmt.Fprintf(client, "HTTP/1.1 %d %s\r\nConnection: close\r\nContent-Length: 0\r\n\r\n", status, fasthttp.StatusMessage(status))
		return status
	}
	defer upstream.Close()
	// The server wrapper may buffer the first bytes sent along with CONNECT.
	// Only use the underlying TCP connection for half-close and cancellation.
	raw := client.(interface{ UnsafeRawConn() net.Conn }).UnsafeRawConn()
	abort := func() { upstream.Close(); raw.Close() }
	stop := context.AfterFunc(h.tunnels, abort)
	defer stop()

	touch := func() {
		if h.idle > 0 {
			deadline := time.Now().Add(h.idle)
			raw.SetDeadline(deadline)
			upstream.SetDeadline(deadline)
		}
	}
	touch()
	h.metrics.IncrementTunnels()
	defer h.metrics.DecrementTunnels()
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		h.metrics.RecordError("tunnel", "handshake_failed")
		return 502
	}
	pump := func(dst net.Conn, src io.Reader, writeSide net.Conn) int64 {
		n, err := io.Copy(activeWriter{dst, touch}, src)
		if err == nil {
			if tcp, ok := writeSide.(interface{ CloseWrite() error }); ok {
				err = tcp.CloseWrite()
			} else {
				abort()
			}
		}
		if err != nil {
			abort()
		}
		return n
	}
	sent := make(chan int64, 1)
	go func() { sent <- pump(client, upstream, raw) }()
	received := pump(upstream, client, upstream)
	h.metrics.BytesSent.WithLabelValues("tunnel").Add(float64(<-sent))
	h.metrics.BytesReceived.WithLabelValues("tunnel").Add(float64(received))
	return 200
}

type activeWriter struct {
	dst   io.Writer
	touch func()
}

func (w activeWriter) Write(p []byte) (int, error) {
	w.touch()
	return w.dst.Write(p)
}
