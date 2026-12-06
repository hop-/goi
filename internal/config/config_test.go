package config

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/pflag"
)

// envOf returns an env func over m.
func envOf(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestDefaults(t *testing.T) {
	c, err := Load(envOf(map[string]string{"HOME": "/home/u"}))
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		Host: "127.0.0.1", TCP: true, TCPPort: 4554, QUIC: true, QUICPort: 4554,
		MCPHTTP: true, MCPPort: 4555, RootDir: filepath.Join("/home/u", ".goi"),
		Storage: "sqlite", LogLevel: "info", LogFormat: "text",
		MaxMessageBytes: MiB, MaxFetchBytes: 4 * MiB, MCPMaxResultBytes: MiB,
		DefaultMaxAge: 168 * time.Hour, DefaultAckWait: 30 * time.Second, DefaultMaxDeliver: 5,
		AutoCreateTopics: true, RetentionInterval: time.Minute, IdleTimeout: 60 * time.Second,
		MaxInflightRequests: 64, URL: "quic://127.0.0.1:4554",
	}
	if c != want {
		t.Errorf("defaults:\n got %+v\nwant %+v", c, want)
	}
	if err := c.Validate(); err != nil {
		t.Errorf("defaults don't validate: %v", err)
	}
}

func TestRootDirWithoutHome(t *testing.T) {
	c, err := Load(envOf(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.RootDir != ".goi" {
		t.Errorf("RootDir = %q, want ./.goi", c.RootDir)
	}
}

// TestEveryEnvVar sets every setting from the environment (AC-5).
func TestEveryEnvVar(t *testing.T) {
	env := map[string]string{
		"HOST": "0.0.0.0", "TCP": "false", "TCP_PORT": "5001", "QUIC": "0", "QUIC_PORT": "5002",
		"MCP_HTTP": "false", "MCP_PORT": "5003", "MCP_ADMIN": "true", "TLS_CERT": "c.pem", "TLS_KEY": "k.pem",
		"ROOT_DIR": "/data", "STORAGE": "memory", "LOG_LEVEL": "debug", "LOG_FORMAT": "json",
		"MAX_MESSAGE_BYTES": "2MiB", "MAX_FETCH_BYTES": "512KB", "MCP_MAX_RESULT_BYTES": "1000",
		"DEFAULT_MAX_AGE": "1h", "DEFAULT_ACK_WAIT": "10s", "DEFAULT_MAX_DELIVER": "0",
		"AUTO_CREATE_TOPICS": "false", "RETENTION_INTERVAL": "5s", "IDLE_TIMEOUT": "2m",
		"MAX_INFLIGHT_REQUESTS": "8", "GOI_URL": "tcp://h:1", "GOI_CA_FILE": "ca.pem", "GOI_INSECURE": "true",
	}
	if len(env) != len(Settings()) {
		t.Fatalf("test covers %d variables, table has %d", len(env), len(Settings()))
	}
	c, err := Load(envOf(env))
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		Host: "0.0.0.0", TCP: false, TCPPort: 5001, QUIC: false, QUICPort: 5002,
		MCPHTTP: false, MCPPort: 5003, MCPAdmin: true, TLSCert: "c.pem", TLSKey: "k.pem",
		RootDir: "/data", Storage: "memory", LogLevel: "debug", LogFormat: "json",
		MaxMessageBytes: 2 * MiB, MaxFetchBytes: 512000, MCPMaxResultBytes: 1000,
		DefaultMaxAge: time.Hour, DefaultAckWait: 10 * time.Second, DefaultMaxDeliver: 0,
		AutoCreateTopics: false, RetentionInterval: 5 * time.Second, IdleTimeout: 2 * time.Minute,
		MaxInflightRequests: 8, URL: "tcp://h:1", CAFile: "ca.pem", Insecure: true,
	}
	if c != want {
		t.Errorf("from env:\n got %+v\nwant %+v", c, want)
	}
}

func TestEmptyEnvIsUnset(t *testing.T) {
	env := map[string]string{"HOME": "/h"}
	for _, s := range Settings() {
		env[s.Env] = ""
	}
	c, err := Load(envOf(env))
	if err != nil {
		t.Fatal(err)
	}
	if c != Default("/h") {
		t.Errorf("empty variables changed the config: %+v", c)
	}
}

// TestMalformedEnv: a malformed value fails naming the variable (AC-5).
func TestMalformedEnv(t *testing.T) {
	tests := []struct{ env, value string }{
		{"TCP_PORT", "x"},
		{"TCP", "maybe"},
		{"STORAGE", "postgres"},
		{"LOG_LEVEL", "loud"},
		{"LOG_FORMAT", "xml"},
		{"MAX_MESSAGE_BYTES", "-1"},
		{"MAX_FETCH_BYTES", "lots"},
		{"DEFAULT_ACK_WAIT", "soon"},
		{"DEFAULT_MAX_DELIVER", "1.5"},
	}
	for _, tt := range tests {
		t.Run(tt.env, func(t *testing.T) {
			c, err := Load(envOf(map[string]string{tt.env: tt.value, "HOME": "/h"}))
			if err == nil {
				t.Fatalf("%s=%s: no error", tt.env, tt.value)
			}
			if !strings.Contains(err.Error(), tt.env+":") {
				t.Errorf("error %q doesn't name %s", err, tt.env)
			}
			if c != Default("/h") {
				t.Errorf("a malformed value changed the config")
			}
		})
	}
}

func TestMalformedEnvReportsEvery(t *testing.T) {
	_, err := Load(envOf(map[string]string{"TCP_PORT": "x", "QUIC_PORT": "y"}))
	if err == nil || !strings.Contains(err.Error(), "TCP_PORT") || !strings.Contains(err.Error(), "QUIC_PORT") {
		t.Errorf("err = %v, want both variables", err)
	}
}

// TestPrecedence: flag > env > default for every setting (AC-5).
func TestPrecedence(t *testing.T) {
	flagValues := map[string]string{
		"host": "10.0.0.1", "tcp": "true", "tcp-port": "6001", "quic": "true", "quic-port": "6002",
		"mcp-http": "true", "mcp-port": "6003", "mcp-admin": "false", "tls-cert": "f.pem", "tls-key": "fk.pem",
		"root": "/flag", "storage": "sqlite", "log-level": "warn", "log-format": "text",
		"max-message-bytes": "3MiB", "max-fetch-bytes": "5MiB", "mcp-max-result-bytes": "2KiB",
		"default-max-age": "2h", "default-ack-wait": "20s", "default-max-deliver": "7",
		"auto-create-topics": "true", "retention-interval": "7s", "idle-timeout": "9s",
		"max-inflight-requests": "3", "url": "tls://f:2", "ca-file": "fca.pem", "insecure": "false",
	}
	env := map[string]string{
		"HOST": "0.0.0.0", "TCP": "false", "TCP_PORT": "5001", "QUIC": "false", "QUIC_PORT": "5002",
		"MCP_HTTP": "false", "MCP_PORT": "5003", "MCP_ADMIN": "true", "TLS_CERT": "c.pem", "TLS_KEY": "k.pem",
		"ROOT_DIR": "/data", "STORAGE": "memory", "LOG_LEVEL": "debug", "LOG_FORMAT": "json",
		"MAX_MESSAGE_BYTES": "2MiB", "MAX_FETCH_BYTES": "512KB", "MCP_MAX_RESULT_BYTES": "1000",
		"DEFAULT_MAX_AGE": "1h", "DEFAULT_ACK_WAIT": "10s", "DEFAULT_MAX_DELIVER": "0",
		"AUTO_CREATE_TOPICS": "false", "RETENTION_INTERVAL": "5s", "IDLE_TIMEOUT": "2m",
		"MAX_INFLIGHT_REQUESTS": "8", "GOI_URL": "tcp://h:1", "GOI_CA_FILE": "ca.pem", "GOI_INSECURE": "true",
	}
	for _, s := range Settings() {
		t.Run(s.Env, func(t *testing.T) {
			// default only
			def := Default("/h")
			fs := pflag.NewFlagSet("t", pflag.ContinueOnError)
			c := def
			RegisterFlags(fs, &c, s.Scope)
			if err := fs.Parse(nil); err != nil {
				t.Fatal(err)
			}
			if got := s.value(&c).String(); got != s.value(&def).String() {
				t.Errorf("no env, no flag: %s, want default %s", got, s.value(&def).String())
			}

			// env over default
			c, err := Load(envOf(map[string]string{s.Env: env[s.Env], "HOME": "/h"}))
			if err != nil {
				t.Fatal(err)
			}
			envVal := s.value(&c).String()
			fs = pflag.NewFlagSet("t", pflag.ContinueOnError)
			RegisterFlags(fs, &c, s.Scope)
			if err := fs.Parse(nil); err != nil {
				t.Fatal(err)
			}
			if got := s.value(&c).String(); got != envVal || got == s.value(&def).String() {
				t.Errorf("env only: %s, want env value %s", got, envVal)
			}
			if f := fs.Lookup(s.Flag); f == nil || f.DefValue != envVal {
				t.Errorf("flag default should show the env value %s: %+v", envVal, f)
			}

			// flag over env
			fs = pflag.NewFlagSet("t", pflag.ContinueOnError)
			RegisterFlags(fs, &c, s.Scope)
			if err := fs.Parse([]string{"--" + s.Flag + "=" + flagValues[s.Flag]}); err != nil {
				t.Fatal(err)
			}
			// The flag's parsed value, set on a fresh config without flags.
			fresh := Default("/h")
			want := s.value(&fresh)
			if err := want.Set(flagValues[s.Flag]); err != nil {
				t.Fatal(err)
			}
			if got := s.value(&c).String(); got == envVal || got != want.String() {
				t.Errorf("flag over env: %s, want the flag's value %s (env %s)", got, want.String(), envVal)
			}
		})
	}
}

func TestBoolFlagWithoutValue(t *testing.T) {
	c := Default("/h")
	c.MCPAdmin = false
	fs := pflag.NewFlagSet("t", pflag.ContinueOnError)
	RegisterFlags(fs, &c, ScopeServer)
	if err := fs.Parse([]string{"--mcp-admin", "--tcp=false"}); err != nil {
		t.Fatal(err)
	}
	if !c.MCPAdmin || c.TCP {
		t.Errorf("MCPAdmin=%v TCP=%v, want true false", c.MCPAdmin, c.TCP)
	}
}

func TestShortRootFlag(t *testing.T) {
	c := Default("/h")
	fs := pflag.NewFlagSet("t", pflag.ContinueOnError)
	RegisterFlags(fs, &c, ScopeServer)
	if err := fs.Parse([]string{"-R", "/x"}); err != nil {
		t.Fatal(err)
	}
	if c.RootDir != "/x" {
		t.Errorf("RootDir = %q", c.RootDir)
	}
}

func TestMalformedFlag(t *testing.T) {
	c := Default("/h")
	fs := pflag.NewFlagSet("t", pflag.ContinueOnError)
	fs.SetOutput(&strings.Builder{})
	RegisterFlags(fs, &c, ScopeServer)
	for _, args := range [][]string{{"--tcp-port=x"}, {"--storage=pg"}, {"--max-message-bytes=1.5B"}, {"--idle-timeout=1"}} {
		if err := fs.Parse(args); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
}

func TestScopes(t *testing.T) {
	c := Default("/h")
	server := pflag.NewFlagSet("s", pflag.ContinueOnError)
	RegisterFlags(server, &c, ScopeServer)
	client := pflag.NewFlagSet("c", pflag.ContinueOnError)
	RegisterFlags(client, &c, ScopeClient)
	if server.Lookup("url") != nil || client.Lookup("host") != nil {
		t.Error("a flag is registered in the wrong scope")
	}
	if client.Lookup("url") == nil || client.Lookup("ca-file") == nil || client.Lookup("insecure") == nil {
		t.Error("client flags missing")
	}
}

func TestRegisterFlagsFor(t *testing.T) {
	c := Default("/h")
	fs := pflag.NewFlagSet("t", pflag.ContinueOnError)
	RegisterFlagsFor(fs, &c, "MCP_PORT", "MCP_HTTP")
	n := 0
	fs.VisitAll(func(*pflag.Flag) { n++ })
	if n != 2 || fs.Lookup("mcp-port") == nil || fs.Lookup("mcp-http").NoOptDefVal != "true" {
		t.Errorf("registered %d flags", n)
	}
	defer func() {
		if recover() == nil {
			t.Error("unknown setting: no panic")
		}
	}()
	RegisterFlagsFor(fs, &c, "NOPE")
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name   string
		change func(*Config)
		want   string // substring of the error; "" = valid
	}{
		{"defaults", func(*Config) {}, ""},
		{"tls both", func(c *Config) { c.TLSCert, c.TLSKey = "c", "k" }, ""},
		{"tls cert only", func(c *Config) { c.TLSCert = "c" }, "TLS_CERT and TLS_KEY"},
		{"tls key only", func(c *Config) { c.TLSKey = "k" }, "TLS_CERT and TLS_KEY"},
		{"no listener", func(c *Config) { c.TCP, c.QUIC, c.MCPHTTP = false, false, false }, "every listener is off"},
		{"only mcp", func(c *Config) { c.TCP, c.QUIC = false, false }, ""},
		{"only quic", func(c *Config) { c.TCP, c.MCPHTTP = false, false }, ""},
		{"memory storage", func(c *Config) { c.Storage = StorageMemory }, ""},
		{"bad storage", func(c *Config) { c.Storage = "pg" }, "STORAGE"},
		{"port too big", func(c *Config) { c.TCPPort = 70000 }, "TCP_PORT"},
		{"negative port", func(c *Config) { c.QUICPort = -1 }, "QUIC_PORT"},
		{"off listener port ignored", func(c *Config) { c.MCPHTTP, c.MCPPort = false, 99999 }, ""},
		{"tcp and mcp same port", func(c *Config) { c.MCPPort = c.TCPPort }, "TCP_PORT and MCP_PORT"},
		{"ephemeral ports", func(c *Config) { c.TCPPort, c.MCPPort, c.QUICPort = 0, 0, 0 }, ""},
		{"empty root", func(c *Config) { c.RootDir = "" }, "ROOT_DIR"},
		{"zero message bytes", func(c *Config) { c.MaxMessageBytes = 0 }, "MAX_MESSAGE_BYTES"},
		{"zero fetch bytes", func(c *Config) { c.MaxFetchBytes = 0 }, "MAX_FETCH_BYTES"},
		{"zero mcp bytes", func(c *Config) { c.MCPMaxResultBytes = 0 }, "MCP_MAX_RESULT_BYTES"},
		{"negative max age", func(c *Config) { c.DefaultMaxAge = -time.Second }, "DEFAULT_MAX_AGE"},
		{"zero max age", func(c *Config) { c.DefaultMaxAge = 0 }, ""},
		{"ack wait too small", func(c *Config) { c.DefaultAckWait = 999 * time.Millisecond }, "DEFAULT_ACK_WAIT"},
		{"ack wait min", func(c *Config) { c.DefaultAckWait = time.Second }, ""},
		{"ack wait max", func(c *Config) { c.DefaultAckWait = 12 * time.Hour }, ""},
		{"ack wait too big", func(c *Config) { c.DefaultAckWait = 12*time.Hour + 1 }, "DEFAULT_ACK_WAIT"},
		{"negative max deliver", func(c *Config) { c.DefaultMaxDeliver = -1 }, "DEFAULT_MAX_DELIVER"},
		{"zero retention interval", func(c *Config) { c.RetentionInterval = 0 }, "RETENTION_INTERVAL"},
		{"zero idle timeout", func(c *Config) { c.IdleTimeout = 0 }, "IDLE_TIMEOUT"},
		{"zero inflight", func(c *Config) { c.MaxInflightRequests = 0 }, "MAX_INFLIGHT_REQUESTS"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := Default("/h")
			tt.change(&c)
			err := c.Validate()
			if tt.want == "" {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want it to mention %q", err, tt.want)
			}
		})
	}
}

func TestValidateJoinsErrors(t *testing.T) {
	c := Default("/h")
	c.TLSCert = "c"
	c.Storage = "x"
	err := c.Validate()
	if err == nil || !strings.Contains(err.Error(), "TLS_CERT") || !strings.Contains(err.Error(), "STORAGE") {
		t.Errorf("err = %v", err)
	}
	var joined interface{ Unwrap() []error }
	if !errors.As(err, &joined) {
		t.Error("errors are not joined")
	}
}

// TestMarkdownMatchesFlags: the docs table and the flags come from one
// table, so every flag is documented with its default (AC-5).
func TestMarkdownMatchesFlags(t *testing.T) {
	for _, scope := range []Scope{ScopeServer, ScopeClient} {
		md := Markdown(scope)
		c := Default("/h")
		fs := pflag.NewFlagSet("t", pflag.ContinueOnError)
		RegisterFlags(fs, &c, scope)
		rows := strings.Count(md, "\n") - 2
		n := 0
		fs.VisitAll(func(f *pflag.Flag) {
			n++
			if !strings.Contains(md, "--"+f.Name+"`") {
				t.Errorf("flag --%s not in the docs table", f.Name)
			}
		})
		if rows != n {
			t.Errorf("scope %d: %d doc rows, %d flags", scope, rows, n)
		}
	}
	md := Markdown(ScopeServer)
	for _, want := range []string{
		"| `--host` | `HOST` | `127.0.0.1` |",
		"| `-R, --root` | `ROOT_DIR` | `~/.goi` |",
		"| `--tls-cert` | `TLS_CERT` | none |",
		"| `--default-max-age` | `DEFAULT_MAX_AGE` | `168h` |",
		"| `--max-fetch-bytes` | `MAX_FETCH_BYTES` | `4MiB` |",
		"| `--retention-interval` | `RETENTION_INTERVAL` | `1m` |",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("docs table lacks %q", want)
		}
	}
}

func TestSettingsIsACopy(t *testing.T) {
	s := Settings()
	s[0].Env = "CHANGED"
	if Settings()[0].Env == "CHANGED" {
		t.Error("Settings returned the table itself")
	}
}

func TestFormatDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0: "0s", 30 * time.Second: "30s", time.Minute: "1m", 168 * time.Hour: "168h",
		90 * time.Minute: "1h30m", 61 * time.Second: "1m1s", 1500 * time.Millisecond: "1.5s",
	} {
		if got := formatDuration(d); got != want {
			t.Errorf("formatDuration(%v) = %q, want %q", d, got, want)
		}
		if back, err := time.ParseDuration(formatDuration(d)); err != nil || back != d {
			t.Errorf("round trip %v: %v %v", d, back, err)
		}
	}
}

func TestValueTypes(t *testing.T) {
	c := Default("/h")
	types := map[string]string{}
	for _, s := range Settings() {
		types[s.Env] = s.value(&c).Type()
	}
	for env, want := range map[string]string{"HOST": "string", "TCP": "bool", "TCP_PORT": "int", "IDLE_TIMEOUT": "duration", "MAX_MESSAGE_BYTES": "size", "STORAGE": "string"} {
		if types[env] != want {
			t.Errorf("%s type %q, want %q", env, types[env], want)
		}
	}
	var nilValue parsedValue[int]
	if nilValue.String() != "" {
		t.Error("nil value String not empty")
	}
}
