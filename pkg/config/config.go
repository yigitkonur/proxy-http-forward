// Package config provides configuration management for the proxy server.
// It supports YAML configuration files and environment variable overrides.
package config

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/viper"
)

// Config holds all configuration for the proxy server.
type Config struct {
	Server  ServerConfig  `mapstructure:"server"`
	Proxy   ProxyConfig   `mapstructure:"proxy"`
	Logging LoggingConfig `mapstructure:"logging"`
	Metrics MetricsConfig `mapstructure:"metrics"`
}

// ServerConfig holds HTTP server configuration.
type ServerConfig struct {
	Address            string        `mapstructure:"address"`
	ReadTimeout        time.Duration `mapstructure:"read_timeout"`
	WriteTimeout       time.Duration `mapstructure:"write_timeout"`
	IdleTimeout        time.Duration `mapstructure:"idle_timeout"`
	MaxConnsPerIP      int           `mapstructure:"max_conns_per_ip"`
	MaxRequestsPerConn int           `mapstructure:"max_requests_per_conn"`
}

// ProxyConfig holds proxy-specific configuration.
type ProxyConfig struct {
	DialTimeout      time.Duration `mapstructure:"dial_timeout"`
	ResponseTimeout  time.Duration `mapstructure:"response_timeout"`
	MaxRequestBytes  int64         `mapstructure:"max_request_bytes"`
	MaxResponseBytes int64         `mapstructure:"max_response_bytes"`
	MaxIdleConns     int           `mapstructure:"max_idle_conns"`
}

// LoggingConfig holds logging configuration.
type LoggingConfig struct {
	Level  string `mapstructure:"level"`
	Format string `mapstructure:"format"`
	Output string `mapstructure:"output"`
}

// DefaultMetricsPath applies to both omitted and explicitly empty paths.
const DefaultMetricsPath = "/metrics"

// MetricsConfig holds Prometheus metrics configuration.
type MetricsConfig struct {
	Enabled bool   `mapstructure:"enabled"`
	Address string `mapstructure:"address"`
	Path    string `mapstructure:"path"`
}

// Load reads configuration from file and environment variables.
// Environment variables use PROXY_ prefix and underscore separators.
// Example: PROXY_SERVER_ADDRESS overrides server.address
func Load(configPath string) (*Config, error) {
	v := viper.New()

	// Set defaults
	setDefaults(v)

	v.SetConfigType("yaml")
	if configPath == "" {
		var err error
		configPath, err = discover()
		if err != nil {
			return nil, err
		}
	}
	if configPath != "" {
		v.SetConfigFile(configPath)
		if err := v.ReadInConfig(); err != nil {
			return nil, fmt.Errorf("read %s: %w", configPath, err)
		}
	}

	// Environment variable support
	v.SetEnvPrefix("PROXY")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()

	var cfg Config
	if err := v.Unmarshal(&cfg); err != nil {
		return nil, fmt.Errorf("failed to unmarshal config: %w", err)
	}

	if cfg.Metrics.Path == "" {
		cfg.Metrics.Path = DefaultMetricsPath
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}

	return &cfg, nil
}

// Only discover documented YAML names. Unrelated config.json or .env files
// in a working directory must not silently take precedence over config.yaml.
func discover() (string, error) {
	dirs := []string{".", "/etc/proxy"}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".proxy"))
	}
	for _, dir := range dirs {
		for _, name := range []string{"config.yaml", "config.yml"} {
			path := filepath.Join(dir, name)
			if _, err := os.Stat(path); err == nil {
				return path, nil
			} else if !os.IsNotExist(err) {
				return "", err
			}
		}
	}
	return "", nil
}

// setDefaults configures default values for all settings.
func setDefaults(v *viper.Viper) {
	// Server defaults
	v.SetDefault("server.address", ":8080")
	v.SetDefault("server.read_timeout", "30s")
	v.SetDefault("server.write_timeout", "30s")
	v.SetDefault("server.idle_timeout", "120s")
	v.SetDefault("server.max_conns_per_ip", 10000)
	v.SetDefault("server.max_requests_per_conn", 0)

	// Proxy defaults
	v.SetDefault("proxy.dial_timeout", "10s")
	v.SetDefault("proxy.response_timeout", "60s")
	v.SetDefault("proxy.max_idle_conns", 1000)
	v.SetDefault("proxy.max_request_bytes", 0)
	v.SetDefault("proxy.max_response_bytes", 0)

	// Logging defaults
	v.SetDefault("logging.level", "info")
	v.SetDefault("logging.format", "console")
	v.SetDefault("logging.output", "stdout")

	// Metrics defaults
	v.SetDefault("metrics.enabled", true)
	v.SetDefault("metrics.address", ":9090")
	v.SetDefault("metrics.path", DefaultMetricsPath)
}

// Validate checks the configuration for errors.
func (c *Config) Validate() error {
	if err := validateAddress("server.address", c.Server.Address); err != nil {
		return err
	}
	if c.Server.ReadTimeout < 0 || c.Server.WriteTimeout < 0 || c.Server.IdleTimeout < 0 {
		return fmt.Errorf("server timeouts must be >= 0")
	}
	if c.Server.MaxConnsPerIP < 0 || c.Server.MaxRequestsPerConn < 0 {
		return fmt.Errorf("server connection and request limits must be >= 0")
	}
	if c.Proxy.DialTimeout <= 0 {
		return fmt.Errorf("proxy.dial_timeout must be > 0")
	}
	if c.Proxy.ResponseTimeout < 0 {
		return fmt.Errorf("proxy.response_timeout must be >= 0")
	}
	if c.Proxy.MaxIdleConns < 0 || c.Proxy.MaxRequestBytes < 0 || c.Proxy.MaxResponseBytes < 0 {
		return fmt.Errorf("proxy connection and body limits must be >= 0")
	}
	switch c.Logging.Format {
	case "", "console", "json":
	default:
		return fmt.Errorf("logging.format must be console or json")
	}
	if c.Metrics.Enabled {
		if err := validateAddress("metrics.address", c.Metrics.Address); err != nil {
			return err
		}
		if path := c.Metrics.Path; path != "" && (!strings.HasPrefix(path, "/") || strings.ContainsAny(path, "?#{} \r\n\t")) {
			return fmt.Errorf("metrics.path must be an absolute URL path")
		}
		if c.Metrics.Address == c.Server.Address && !strings.HasSuffix(c.Server.Address, ":0") {
			return fmt.Errorf("metrics.address must differ from server.address")
		}
	}
	return nil
}

func validateAddress(key, addr string) error {
	_, port, err := net.SplitHostPort(addr)
	if err == nil {
		_, err = strconv.ParseUint(port, 10, 16)
	}
	if err != nil {
		return fmt.Errorf("%s must be host:port with a numeric port: %w", key, err)
	}
	return nil
}
