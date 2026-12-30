# proxy-http-forward

An HTTP/1.1 forward proxy in Go with streaming requests and responses, opaque CONNECT tunnels and a separate Prometheus endpoint.

**The defaults listen on all interfaces on ports 8080 and 9090.** There is no authentication, ACL, destination filtering or listener TLS. Keep the proxy and metrics on a trusted network. Use loopback addresses for local development.

## Build and run

Build with Go 1.26 or later. The Docker builder uses Go 1.27.5.

```sh
make build
./build/proxy -version
PROXY_SERVER_ADDRESS=127.0.0.1:8080 \
PROXY_METRICS_ADDRESS=127.0.0.1:9090 \
./build/proxy -config config.yaml
```

In another shell, start a local origin in a temporary directory.

```sh
dir=$(mktemp -d)
printf 'hello through proxy\n' > "$dir/index.html"
python3 -m http.server 8000 --bind 127.0.0.1 --directory "$dir"
```

Send traffic through the proxy, even if your environment bypasses proxies on loopback.

```sh
curl --noproxy '' -x http://127.0.0.1:8080 http://127.0.0.1:8000/
curl --noproxy '' -x http://127.0.0.1:8080 --proxytunnel http://127.0.0.1:8000/
curl --noproxy '*' http://127.0.0.1:9090/metrics | grep '^proxy_requests_total'
```

Both requests should print the greeting. The metrics show one HTTP request and one CONNECT. Sending a direct GET to port 8080 returns 400. Send SIGINT or SIGTERM to stop the proxy. It closes tunnels, drains HTTP and metrics under a shared 30-second deadline, then closes outstanding connections. A listener failure triggers the same 30-second drain budget. Bind or shutdown failures exit nonzero.

## Configuration

The CLI accepts `-config PATH` or searches the working directory, `/etc/proxy`, then `~/.proxy`. Each directory is checked for `config.yaml`, then `config.yml`. Only the first file is read. Missing explicit files and invalid settings fail startup. With no discovered file the [sample settings](config.yaml) apply.

Nonempty environment variables override file values. Use `PROXY_<SECTION>_<KEY>`, for example `PROXY_PROXY_DIAL_TIMEOUT=2s`, `PROXY_METRICS_ENABLED=false` or `PROXY_LOGGING_LEVEL=debug`. The metrics path is a literal absolute path. An empty or omitted path defaults to `/metrics`. A port of zero requests an ephemeral port. Embedded callers can read the bound addresses with `Server.Addresses()`.

| Setting | Default | Meaning |
| --- | --- | --- |
| server.read_timeout / write_timeout | 30s each | Downstream HTTP read and write deadlines |
| server.idle_timeout | 120s | HTTP keep-alive idle timeout and CONNECT inactivity limit in either direction. Zero disables the tunnel deadline |
| server.max_conns_per_ip | 10000 | Concurrent clients per IP, including tunnels |
| server.max_requests_per_conn | 0 | Zero allows unlimited requests |
| proxy.dial_timeout | 10s | Maximum connection time for HTTP and CONNECT |
| proxy.response_timeout | 60s | Upstream HTTP request deadline, including streamed transfers |
| proxy.max_idle_conns | 1000 | Historical name for the shared fasthttp client's per-host connection limit |
| proxy.max_request_bytes / max_response_bytes | 0 each | Optional HTTP body limits in bytes. Zero streams without a size cap |

### Forwarding behavior

- Send absolute HTTP URLs. The target determines the upstream Host. The proxy rejects origin-form requests and connections back to its own listener. The Go network dialer checks the resolved destination before connecting. It uses system name resolution without a separate one-hour application DNS cache.
- Header names are normalized. Hop-by-hop fields and fields named by Connection are removed on both legs. Framing is regenerated. The proxy appends the client IP to X-Forwarded-For. Clients can supply earlier entries. Upstream Server headers may be forwarded and the proxy's own responses may include a Server header.
- HTTP request bodies stream once, including multipart and chunked uploads. An oversized request returns 413. With an unknown length, the upstream may already have received a prefix. An oversized declared response returns 502. Upstream timeouts before headers return 504. After headers have been sent, a stream failure or limit closes the connection and increments the error counter.
- CONNECT uses the request authority, with port 443 when omitted. After a successful dial the proxy relays bytes without inspecting TLS. A TCP half-close is passed to the other side so the reverse direction can finish.

## Metrics

The default endpoint is `/metrics` on port 9090. Each server has its own registry. Unrecognized methods share the label `OTHER`. Active connections count in-flight HTTP exchanges and CONNECT operations. Tunnel counters and durations are recorded when the tunnel ends.

| Metric | Type | Labels |
| --- | --- | --- |
| proxy_requests_total | counter | method, status, type |
| proxy_request_duration_seconds | histogram | method, type |
| proxy_active_connections | gauge | |
| proxy_bytes_sent_total | counter | type |
| proxy_bytes_received_total | counter | type |
| proxy_errors_total | counter | type, reason |
| proxy_tunnel_connections | gauge | |

## Development and Docker

```sh
make vet test                   # includes the race detector and loopback tests
make build-all                  # Linux amd64 and macOS arm64
make docker-build
docker run --rm -p 127.0.0.1:8080:8080 -p 127.0.0.1:9090:9090 proxy-http-forward:latest
```

The image builds for the selected platform, runs as a non-root user and probes the default metrics endpoint. Override or disable that health check if you move or disable metrics.

## License

MIT
