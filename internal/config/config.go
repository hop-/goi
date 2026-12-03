// Package config is goi's typed configuration. Every setting has a built-in
// default, an environment variable and a flag; the precedence is
// flag > environment variable > default. One table (Settings) drives both
// the environment loading, the flag registration and the generated
// "goi docs config" topic, so they can't drift apart.
package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"time"
)

// Storage engines.
const (
	StorageSQLite = "sqlite"
	StorageMemory = "memory"
)

// Config is goi's configuration. The zero value is not useful; start from
// Default or Load.
type Config struct {
	// Host is the listen host of every listener (env HOST).
	Host string

	TCP      bool // TCP listener on (env TCP)
	TCPPort  int  // env TCP_PORT
	QUIC     bool // QUIC listener on (env QUIC)
	QUICPort int  // env QUIC_PORT
	MCPHTTP  bool // MCP HTTP listener on (env MCP_HTTP)
	MCPPort  int  // env MCP_PORT
	MCPAdmin bool // register the MCP admin tools (env MCP_ADMIN)

	// TLSCert and TLSKey are PEM files; both or neither (env TLS_CERT,
	// TLS_KEY).
	TLSCert string
	TLSKey  string

	// RootDir is the data directory (env ROOT_DIR).
	RootDir string
	// Storage is StorageSQLite or StorageMemory (env STORAGE).
	Storage string

	// LogLevel is debug, info, warn or error (env LOG_LEVEL); LogFormat is
	// text or json (env LOG_FORMAT).
	LogLevel  string
	LogFormat string

	MaxMessageBytes   ByteSize // R-20 (env MAX_MESSAGE_BYTES)
	MaxFetchBytes     ByteSize // R-21 (env MAX_FETCH_BYTES)
	MCPMaxResultBytes ByteSize // R-33 (env MCP_MAX_RESULT_BYTES)

	// Topic defaults (R-19).
	DefaultMaxAge     time.Duration // env DEFAULT_MAX_AGE; 0 = forever
	DefaultAckWait    time.Duration // env DEFAULT_ACK_WAIT
	DefaultMaxDeliver int           // env DEFAULT_MAX_DELIVER; 0 = unlimited

	AutoCreateTopics    bool          // R-18 (env AUTO_CREATE_TOPICS)
	RetentionInterval   time.Duration // R-10 (env RETENTION_INTERVAL)
	IdleTimeout         time.Duration // R-25 (env IDLE_TIMEOUT)
	MaxInflightRequests int           // R-24 (env MAX_INFLIGHT_REQUESTS)

	// Client settings, read by the client and mcp commands only.
	URL      string // env GOI_URL
	CAFile   string // env GOI_CA_FILE
	Insecure bool   // env GOI_INSECURE
}

// rootDirName is the data directory's name under the home directory.
const rootDirName = ".goi"

// Ack wait bounds (R-19).
const (
	MinAckWait = time.Second
	MaxAckWait = 12 * time.Hour
)

// Default returns the configuration of an empty environment, with RootDir
// under home ("./.goi" when home is empty).
func Default(home string) Config {
	if home == "" {
		home = "."
	}
	return Config{
		Host:                "127.0.0.1",
		TCP:                 true,
		TCPPort:             4554,
		QUIC:                true,
		QUICPort:            4554,
		MCPHTTP:             true,
		MCPPort:             4555,
		RootDir:             filepath.Join(home, rootDirName),
		Storage:             StorageSQLite,
		LogLevel:            "info",
		LogFormat:           "text",
		MaxMessageBytes:     MiB,
		MaxFetchBytes:       4 * MiB,
		MCPMaxResultBytes:   MiB,
		DefaultMaxAge:       168 * time.Hour,
		DefaultAckWait:      30 * time.Second,
		DefaultMaxDeliver:   5,
		AutoCreateTopics:    true,
		RetentionInterval:   time.Minute,
		IdleTimeout:         60 * time.Second,
		MaxInflightRequests: 64,
		URL:                 "quic://127.0.0.1:4554",
	}
}

// Load returns the defaults overridden by the environment that env reads
// (os.Getenv in production). An empty variable counts as unset. A malformed
// value is an error naming the variable; every malformed variable is
// reported, joined. Load doesn't Validate: flags may still change the
// values.
func Load(env func(string) string) (Config, error) {
	c := Default(env("HOME"))
	var errs []error
	for _, s := range settings {
		v := env(s.Env)
		if v == "" {
			continue
		}
		if err := s.value(&c).Set(v); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", s.Env, err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return c, fmt.Errorf("loading configuration from the environment: %w", err)
	}
	return c, nil
}

// Validate checks the rules that span settings or ranges a parser can't
// see: TLS files both or neither, at least one listener on, valid ports and
// positive limits.
func (c Config) Validate() error {
	var errs []error
	if (c.TLSCert == "") != (c.TLSKey == "") {
		errs = append(errs, errors.New("TLS_CERT and TLS_KEY (--tls-cert, --tls-key) must be set together"))
	}
	if !c.TCP && !c.QUIC && !c.MCPHTTP {
		errs = append(errs, errors.New("every listener is off: enable at least one of TCP, QUIC, MCP_HTTP (--tcp, --quic, --mcp-http)"))
	}
	for _, p := range []struct {
		name string
		on   bool
		port int
	}{{"TCP_PORT", c.TCP, c.TCPPort}, {"QUIC_PORT", c.QUIC, c.QUICPort}, {"MCP_PORT", c.MCPHTTP, c.MCPPort}} {
		if p.on && (p.port < 0 || p.port > 65535) {
			errs = append(errs, fmt.Errorf("%s %d: must be 0-65535", p.name, p.port))
		}
	}
	if c.TCP && c.MCPHTTP && c.TCPPort == c.MCPPort && c.TCPPort != 0 {
		errs = append(errs, fmt.Errorf("TCP_PORT and MCP_PORT are both %d: both are TCP ports", c.TCPPort))
	}
	if c.Storage != StorageSQLite && c.Storage != StorageMemory {
		errs = append(errs, fmt.Errorf("STORAGE %q: use %s or %s", c.Storage, StorageSQLite, StorageMemory))
	}
	if c.RootDir == "" {
		errs = append(errs, errors.New("ROOT_DIR (-R, --root) must not be empty"))
	}
	for _, b := range []struct {
		name string
		v    ByteSize
	}{{"MAX_MESSAGE_BYTES", c.MaxMessageBytes}, {"MAX_FETCH_BYTES", c.MaxFetchBytes}, {"MCP_MAX_RESULT_BYTES", c.MCPMaxResultBytes}} {
		if b.v <= 0 {
			errs = append(errs, fmt.Errorf("%s %s: must be greater than 0", b.name, b.v))
		}
	}
	if c.DefaultMaxAge < 0 {
		errs = append(errs, fmt.Errorf("DEFAULT_MAX_AGE %s: must not be negative", c.DefaultMaxAge))
	}
	if c.DefaultAckWait < MinAckWait || c.DefaultAckWait > MaxAckWait {
		errs = append(errs, fmt.Errorf("DEFAULT_ACK_WAIT %s: must be %s-%s", c.DefaultAckWait, MinAckWait, MaxAckWait))
	}
	if c.DefaultMaxDeliver < 0 {
		errs = append(errs, fmt.Errorf("DEFAULT_MAX_DELIVER %d: must not be negative", c.DefaultMaxDeliver))
	}
	if c.RetentionInterval <= 0 {
		errs = append(errs, fmt.Errorf("RETENTION_INTERVAL %s: must be greater than 0", c.RetentionInterval))
	}
	if c.IdleTimeout <= 0 {
		errs = append(errs, fmt.Errorf("IDLE_TIMEOUT %s: must be greater than 0", c.IdleTimeout))
	}
	if c.MaxInflightRequests <= 0 {
		errs = append(errs, fmt.Errorf("MAX_INFLIGHT_REQUESTS %d: must be greater than 0", c.MaxInflightRequests))
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}
	return nil
}
