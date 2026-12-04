package config

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/pflag"
)

// Scope says which commands take a setting's flag.
type Scope int

const (
	// ScopeServer settings are flags of "goi" and "goi app".
	ScopeServer Scope = iota
	// ScopeClient settings are flags of the client and mcp commands.
	ScopeClient
)

// Setting is one row of the configuration table.
type Setting struct {
	Env         string // environment variable
	Flag        string // long flag name, without "--"
	Short       string // one-letter shorthand, or ""
	Description string
	Scope       Scope
	// DocDefault replaces the formatted default in the docs when the
	// default depends on the machine (ROOT_DIR).
	DocDefault string
	// value binds the setting to its field of c.
	value func(c *Config) pflag.Value
}

// settings is the configuration table, in documentation order.
var settings = []Setting{
	{Env: "HOST", Flag: "host", Description: "listen host of every listener; 0.0.0.0 = every interface", value: func(c *Config) pflag.Value { return stringValue(&c.Host) }},
	{Env: "TCP", Flag: "tcp", Description: "run the TCP listener (TLS when TLS_CERT/TLS_KEY are set)", value: func(c *Config) pflag.Value { return boolValue(&c.TCP) }},
	{Env: "TCP_PORT", Flag: "tcp-port", Description: "TCP listener port", value: func(c *Config) pflag.Value { return intValue(&c.TCPPort) }},
	{Env: "QUIC", Flag: "quic", Description: "run the QUIC listener (UDP, ALPN goi/1)", value: func(c *Config) pflag.Value { return boolValue(&c.QUIC) }},
	{Env: "QUIC_PORT", Flag: "quic-port", Description: "QUIC listener port (UDP)", value: func(c *Config) pflag.Value { return intValue(&c.QUICPort) }},
	{Env: "MCP_HTTP", Flag: "mcp-http", Description: "serve MCP over HTTP at /mcp, with /healthz", value: func(c *Config) pflag.Value { return boolValue(&c.MCPHTTP) }},
	{Env: "MCP_PORT", Flag: "mcp-port", Description: "MCP HTTP port", value: func(c *Config) pflag.Value { return intValue(&c.MCPPort) }},
	{Env: "MCP_ADMIN", Flag: "mcp-admin", Description: "register the MCP admin tools (create, update, delete, purge, reset, replay)", value: func(c *Config) pflag.Value { return boolValue(&c.MCPAdmin) }},
	{Env: "TLS_CERT", Flag: "tls-cert", Description: "TLS certificate file (PEM); with TLS_KEY. Without both, QUIC uses an in-memory self-signed certificate and TCP is plaintext", value: func(c *Config) pflag.Value { return stringValue(&c.TLSCert) }},
	{Env: "TLS_KEY", Flag: "tls-key", Description: "TLS private key file (PEM); with TLS_CERT", value: func(c *Config) pflag.Value { return stringValue(&c.TLSKey) }},
	{Env: "ROOT_DIR", Flag: "root", Short: "R", Description: "data directory; one server per directory", DocDefault: "~/.goi", value: func(c *Config) pflag.Value { return stringValue(&c.RootDir) }},
	{Env: "STORAGE", Flag: "storage", Description: "storage engine: sqlite or memory (data lost on restart)", value: func(c *Config) pflag.Value {
		return enumValue(&c.Storage, StorageSQLite, StorageMemory)
	}},
	{Env: "LOG_LEVEL", Flag: "log-level", Description: "log level: debug, info, warn or error", value: func(c *Config) pflag.Value {
		return enumValue(&c.LogLevel, "debug", "info", "warn", "error")
	}},
	{Env: "LOG_FORMAT", Flag: "log-format", Description: "log format: text or json", value: func(c *Config) pflag.Value { return enumValue(&c.LogFormat, "text", "json") }},
	{Env: "MAX_MESSAGE_BYTES", Flag: "max-message-bytes", Description: "largest message (payload + headers), e.g. 1MiB", value: func(c *Config) pflag.Value { return &c.MaxMessageBytes }},
	{Env: "MAX_FETCH_BYTES", Flag: "max-fetch-bytes", Description: "byte cap on one fetch result; at least one message is returned", value: func(c *Config) pflag.Value { return &c.MaxFetchBytes }},
	{Env: "MCP_MAX_RESULT_BYTES", Flag: "mcp-max-result-bytes", Description: "byte cap on one MCP fetch or peek result; at least one message is returned", value: func(c *Config) pflag.Value { return &c.MCPMaxResultBytes }},
	{Env: "DEFAULT_MAX_AGE", Flag: "default-max-age", Description: "retention age of new topics; 0 = forever", value: func(c *Config) pflag.Value { return durationValue(&c.DefaultMaxAge) }},
	{Env: "DEFAULT_ACK_WAIT", Flag: "default-ack-wait", Description: "ack deadline of new topics (1s-12h)", value: func(c *Config) pflag.Value { return durationValue(&c.DefaultAckWait) }},
	{Env: "DEFAULT_MAX_DELIVER", Flag: "default-max-deliver", Description: "delivery attempts of new topics before the DLQ; 0 = unlimited", value: func(c *Config) pflag.Value { return intValue(&c.DefaultMaxDeliver) }},
	{Env: "AUTO_CREATE_TOPICS", Flag: "auto-create-topics", Description: "create a missing topic on publish", value: func(c *Config) pflag.Value { return boolValue(&c.AutoCreateTopics) }},
	{Env: "RETENTION_INTERVAL", Flag: "retention-interval", Description: "how often retention deletes old messages", value: func(c *Config) pflag.Value { return durationValue(&c.RetentionInterval) }},
	{Env: "IDLE_TIMEOUT", Flag: "idle-timeout", Description: "close a connection that sent no frame for this long", value: func(c *Config) pflag.Value { return durationValue(&c.IdleTimeout) }},
	{Env: "MAX_INFLIGHT_REQUESTS", Flag: "max-inflight-requests", Description: "requests one connection may have in progress", value: func(c *Config) pflag.Value { return intValue(&c.MaxInflightRequests) }},
	{Env: "GOI_URL", Flag: "url", Scope: ScopeClient, Description: "server URL: quic://, tls:// or tcp://", value: func(c *Config) pflag.Value { return stringValue(&c.URL) }},
	{Env: "GOI_CA_FILE", Flag: "ca-file", Scope: ScopeClient, Description: "CA certificate (PEM) that signs the server certificate", value: func(c *Config) pflag.Value { return stringValue(&c.CAFile) }},
	{Env: "GOI_INSECURE", Flag: "insecure", Scope: ScopeClient, Description: "skip TLS certificate verification (development only)", value: func(c *Config) pflag.Value { return boolValue(&c.Insecure) }},
}

// Settings returns a copy of the configuration table, in documentation
// order.
func Settings() []Setting {
	return append([]Setting(nil), settings...)
}

// Default returns the formatted built-in default of s.
func (s Setting) Default() string {
	if s.DocDefault != "" {
		return s.DocDefault
	}
	c := Default("")
	return s.value(&c).String()
}

// RegisterFlags adds the flags of scope to fs, bound to c. Their defaults
// are c's current values (environment, then built-in default), so parsing
// the flags gives flag > environment variable > default.
func RegisterFlags(fs *pflag.FlagSet, c *Config, scope Scope) {
	for _, s := range settings {
		if s.Scope == scope {
			s.register(fs, c)
		}
	}
}

// RegisterFlagsFor adds the flags of the settings named by their
// environment variables to fs, bound to c, like RegisterFlags. It panics on
// an unknown name, a programming error.
func RegisterFlagsFor(fs *pflag.FlagSet, c *Config, envs ...string) {
	for _, env := range envs {
		i := slices.IndexFunc(settings, func(s Setting) bool { return s.Env == env })
		if i < 0 {
			panic("config: unknown setting " + env)
		}
		settings[i].register(fs, c)
	}
}

func (s Setting) register(fs *pflag.FlagSet, c *Config) {
	v := s.value(c)
	f := fs.VarPF(v, s.Flag, s.Short, s.Description+" (env "+s.Env+")")
	if _, ok := v.(*boolFlag); ok {
		f.NoOptDefVal = "true" // --tcp alone means --tcp=true
	}
}

// Markdown renders the configuration table for the docs, one row per
// setting of scope.
func Markdown(scope Scope) string {
	var b strings.Builder
	b.WriteString("| Flag | Env var | Default | Meaning |\n| --- | --- | --- | --- |\n")
	for _, s := range settings {
		if s.Scope != scope {
			continue
		}
		flag := "`--" + s.Flag + "`"
		if s.Short != "" {
			flag = "`-" + s.Short + ", --" + s.Flag + "`"
		}
		def := s.Default()
		if def == "" {
			def = "none"
		} else {
			def = "`" + def + "`"
		}
		fmt.Fprintf(&b, "| %s | `%s` | %s | %s |\n", flag, s.Env, def, s.Description)
	}
	return b.String()
}

// parsedValue is a pflag.Value over a field of type T.
type parsedValue[T any] struct {
	p      *T
	parse  func(string) (T, error)
	format func(T) string
	typ    string
}

func (v *parsedValue[T]) Set(s string) error {
	x, err := v.parse(s)
	if err != nil {
		return err
	}
	*v.p = x
	return nil
}

func (v *parsedValue[T]) String() string {
	if v.p == nil {
		return ""
	}
	return v.format(*v.p)
}

func (v *parsedValue[T]) Type() string { return v.typ }

// boolFlag marks the boolean values, which take no argument on the command
// line.
type boolFlag = parsedValue[bool]

func stringValue(p *string) pflag.Value {
	return &parsedValue[string]{p: p, parse: func(s string) (string, error) { return s, nil }, format: func(s string) string { return s }, typ: "string"}
}

func boolValue(p *bool) pflag.Value {
	return &boolFlag{p: p, parse: parseBool, format: strconv.FormatBool, typ: "bool"}
}

func intValue(p *int) pflag.Value {
	return &parsedValue[int]{p: p, parse: strconv.Atoi, format: strconv.Itoa, typ: "int"}
}

func durationValue(p *time.Duration) pflag.Value {
	return &parsedValue[time.Duration]{p: p, parse: time.ParseDuration, format: formatDuration, typ: "duration"}
}

func enumValue(p *string, allowed ...string) pflag.Value {
	return &parsedValue[string]{
		p: p,
		parse: func(s string) (string, error) {
			for _, a := range allowed {
				if s == a {
					return s, nil
				}
			}
			return "", fmt.Errorf("invalid value %q: use %s", s, strings.Join(allowed, ", "))
		},
		format: func(s string) string { return s },
		typ:    "string",
	}
}

// parseBool accepts strconv.ParseBool's forms with a clearer error.
func parseBool(s string) (bool, error) {
	b, err := strconv.ParseBool(s)
	if err != nil {
		return false, fmt.Errorf("invalid boolean %q: use true or false", s)
	}
	return b, nil
}

// formatDuration prints d without trailing zero units ("168h", "30s",
// "1m"), so the docs show the values the spec gives.
func formatDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}
