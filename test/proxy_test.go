package test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yigitkonur/proxy-http-forward/pkg/config"
	"github.com/yigitkonur/proxy-http-forward/pkg/handler"
	"github.com/yigitkonur/proxy-http-forward/pkg/metrics"
	"github.com/yigitkonur/proxy-http-forward/pkg/pool"
)

func TestConfigLoad(t *testing.T) {
	t.Run("loads defaults when no config file", func(t *testing.T) {
		cfg, err := config.Load("")
		require.NoError(t, err)
		assert.NotNil(t, cfg)
		assert.Equal(t, ":8080", cfg.Server.Address)
		assert.Equal(t, 10000, cfg.Server.MaxConnsPerIP)
		assert.Equal(t, "info", cfg.Logging.Level)
	})

	t.Run("validates configuration", func(t *testing.T) {
		cfg := &config.Config{
			Server: config.ServerConfig{
				Address:       "",
				MaxConnsPerIP: -1,
			},
		}
		err := cfg.Validate()
		assert.Error(t, err)
	})
}

func TestPoolCreation(t *testing.T) {
	cfg := config.ProxyConfig{
		DialTimeout:     10 * time.Second,
		ResponseTimeout: 60 * time.Second,
		MaxIdleConns:    100,
	}

	p := pool.New(cfg)
	require.NotNil(t, p)

	// Get and put a client
	client := p.Get()
	assert.NotNil(t, client)
	p.Put(client)
	require.Same(t, client, p.Get())
	p.Close()
}

func TestMetrics(t *testing.T) {
	m := metrics.New()
	require.NotNil(t, m)

	// Test recording metrics (won't panic on duplicate registration)
	m.RecordRequest("GET", "200", "http", 0.5)
	m.IncrementConnections()
	m.DecrementConnections()
	m.IncrementTunnels()
	m.DecrementTunnels()
	m.RecordError("http", "timeout")
}

func TestHandlerCreation(t *testing.T) {
	cfg := config.ProxyConfig{
		DialTimeout:     10 * time.Second,
		ResponseTimeout: 60 * time.Second,
		MaxIdleConns:    100,
	}

	p := pool.New(cfg)
	m := metrics.New()
	logger, _ := zap.NewDevelopment()

	h := handler.New(p, m, logger.Sugar(), cfg)
	require.NotNil(t, h)
}

func TestConfigValidation(t *testing.T) {
	tests := []struct {
		name    string
		cfg     config.Config
		wantErr bool
	}{
		{
			name: "valid config",
			cfg: config.Config{
				Server: config.ServerConfig{
					Address:       ":8080",
					MaxConnsPerIP: 100,
				},
				Proxy: config.ProxyConfig{
					DialTimeout: 10 * time.Second,
				},
				Metrics: config.MetricsConfig{
					Enabled: true,
					Address: ":9090",
				},
			},
			wantErr: false,
		},
		{
			name: "empty address",
			cfg: config.Config{
				Server: config.ServerConfig{
					Address: "",
				},
			},
			wantErr: true,
		},
		{
			name: "negative max conns",
			cfg: config.Config{
				Server: config.ServerConfig{
					Address:       ":8080",
					MaxConnsPerIP: -1,
				},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.Validate()
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestConfigPrecedence(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("HOME", dir)
	require.NoError(t, os.WriteFile("config.json", []byte("unrelated"), 0600))
	require.NoError(t, os.WriteFile("config.yaml", []byte("server:\n  address: 127.0.0.1:3000\nproxy:\n  dial_timeout: 7s\n"), 0600))
	t.Setenv("PROXY_SERVER_ADDRESS", "127.0.0.1:3100")
	t.Setenv("PROXY_PROXY_MAX_REQUEST_BYTES", "1024")
	t.Setenv("PROXY_METRICS_ENABLED", "false")
	cfg, err := config.Load("")
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1:3100", cfg.Server.Address)
	require.Equal(t, int64(1024), cfg.Proxy.MaxRequestBytes)
	require.Equal(t, 7*time.Second, cfg.Proxy.DialTimeout)
	require.False(t, cfg.Metrics.Enabled)
	explicit := filepath.Join(dir, "custom.yaml")
	_, err = config.Load(explicit)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, os.WriteFile(explicit, []byte("proxy:\n  dial_timeout: 3s\n"), 0600))
	cfg, err = config.Load(explicit)
	require.NoError(t, err)
	require.Equal(t, 3*time.Second, cfg.Proxy.DialTimeout)
	for _, input := range []string{"server: {idle_timeout: -1s}", "server: {max_requests_per_conn: -1}", "proxy: {response_timeout: -1s}", "proxy: {max_response_bytes: -1}", "logging: {format: wrong}", "metrics: {path: relative}", "server: ["} {
		t.Setenv("PROXY_METRICS_ENABLED", "true")
		require.NoError(t, os.WriteFile(explicit, []byte(input), 0600))
		_, err = config.Load(explicit)
		require.Error(t, err, input)
	}
}

func TestEmptyMetricsPath(t *testing.T) {
	t.Setenv("PROXY_METRICS_PATH", "")
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("metrics: {enabled: true, path: ''}"), 0600))
	cfg, err := config.Load(path)
	require.NoError(t, err)
	require.Equal(t, "/metrics", cfg.Metrics.Path)
}
