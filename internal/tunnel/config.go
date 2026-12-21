// Package tunnel is the tunnel gateway: the server side of the TCP tunnel
// protocol dh-tcp.v1 (docs/tunnel-protocol.md). It runs next to Envoy in the
// proxy pod, listens on 127.0.0.1 only, and receives only requests that
// passed Envoy's filters (token verified, target checked, credentials
// removed, x-dh-user and x-dh-expires set).
package tunnel

import (
	"errors"
	"fmt"
	"strconv"
	"time"
)

// Config holds the gateway's settings. ConfigFromEnv reads them from the
// environment; the chart sets them from its tunnel.* values.
type Config struct {
	// Port is the port of the 127.0.0.1 listener (LISTEN_PORT).
	Port int
	// LocalDomain is the namespace suffix a target may carry (LOCAL_DOMAIN).
	LocalDomain string
	// TargetNamespace, when set, qualifies bare target hosts before dialing
	// (TARGET_NAMESPACE); empty: the pod's DNS resolves them.
	TargetNamespace string
	// MaxConnections is the total number of sessions (MAX_CONNECTIONS).
	MaxConnections int
	// PingInterval is how often a ping is sent (PING_INTERVAL).
	PingInterval time.Duration
	// LostAfter ends a session when nothing was received for that long while
	// reading the tunnel (LOST_AFTER).
	LostAfter time.Duration
	// DialTimeout bounds the connection to the target (DIAL_TIMEOUT).
	DialTimeout time.Duration
	// DrainTimeout bounds the close handshakes on shutdown (DRAIN_TIMEOUT).
	DrainTimeout time.Duration
	// StopAfter is how long after SIGTERM the gateway keeps answering new
	// tunnels with 503 draining before it exits: Envoy's own drain window
	// (STOP_AFTER).
	StopAfter time.Duration
}

// DefaultConfig returns the protocol's defaults (docs/tunnel-protocol.md).
func DefaultConfig() Config {
	return Config{
		Port:           8082,
		MaxConnections: 1000,
		PingInterval:   20 * time.Second,
		LostAfter:      40 * time.Second,
		DialTimeout:    5 * time.Second,
		DrainTimeout:   10 * time.Second,
		StopAfter:      30 * time.Second,
	}
}

// ConfigFromEnv reads the configuration; getenv is os.Getenv in production.
// Unset variables keep their defaults; LOCAL_DOMAIN is required.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	c := DefaultConfig()
	var errs []error
	intVar := func(name string, dst *int) {
		if v := getenv(name); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", name, err))
				return
			}
			*dst = n
		}
	}
	durVar := func(name string, dst *time.Duration) {
		if v := getenv(name); v != "" {
			d, err := time.ParseDuration(v)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", name, err))
				return
			}
			*dst = d
		}
	}
	intVar("LISTEN_PORT", &c.Port)
	c.LocalDomain = getenv("LOCAL_DOMAIN")
	c.TargetNamespace = getenv("TARGET_NAMESPACE")
	intVar("MAX_CONNECTIONS", &c.MaxConnections)
	durVar("PING_INTERVAL", &c.PingInterval)
	durVar("LOST_AFTER", &c.LostAfter)
	durVar("DIAL_TIMEOUT", &c.DialTimeout)
	durVar("DRAIN_TIMEOUT", &c.DrainTimeout)
	durVar("STOP_AFTER", &c.StopAfter)
	if err := errors.Join(errs...); err != nil {
		return Config{}, err
	}
	return c, c.Validate()
}

// Validate checks the settings.
func (c Config) Validate() error {
	var errs []error
	if c.Port < 1 || c.Port > 65535 {
		errs = append(errs, errors.New("LISTEN_PORT must be 1-65535"))
	}
	if c.LocalDomain == "" {
		errs = append(errs, errors.New("LOCAL_DOMAIN is required"))
	}
	if c.MaxConnections < 1 {
		errs = append(errs, errors.New("MAX_CONNECTIONS must be at least 1"))
	}
	for name, d := range map[string]time.Duration{
		"PING_INTERVAL": c.PingInterval, "LOST_AFTER": c.LostAfter, "DIAL_TIMEOUT": c.DialTimeout, "DRAIN_TIMEOUT": c.DrainTimeout,
	} {
		if d <= 0 {
			errs = append(errs, fmt.Errorf("%s must be positive", name))
		}
	}
	if c.LostAfter <= c.PingInterval {
		errs = append(errs, errors.New("LOST_AFTER must be longer than PING_INTERVAL"))
	}
	if c.StopAfter < 0 {
		errs = append(errs, errors.New("STOP_AFTER must not be negative"))
	}
	return errors.Join(errs...)
}
