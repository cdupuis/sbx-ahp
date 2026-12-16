// Package config turns command-line flags and environment variables into a
// Config. It does no I/O; callers pass the environment and resolver in.
package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultListen            = "127.0.0.1:8765"
	DefaultPollInterval      = 2 * time.Second
	MinPollInterval          = 500 * time.Millisecond
	DefaultCloudPollInterval = 10 * time.Second
	MinCloudPollInterval     = 2 * time.Second
	DefaultCloudKeepalive    = 30 * time.Minute
	MinCloudKeepalive        = 3 * time.Minute
	DefaultCloudIdleLimit    = 2 * time.Hour
	MinCloudIdleLimit        = time.Minute
)

// Env is what parsing reads from the process.
type Env struct {
	Getenv    func(string) string
	ConfigDir string // os.UserConfigDir()
}

// Config holds the settings of every subcommand. A subcommand that takes no
// flag for a field leaves it at its default.
type Config struct {
	Listen                 string
	AllowRemote            bool
	AllowQueryToken        bool
	Sandboxes              []string
	AllowOrigins           []string // normalized, see NormalizeOrigin
	TokenFile              string
	Socket                 string // "" uses the SDK default
	PollInterval           time.Duration
	MaxClients             int
	MaxSessionsPerSandbox  int
	MaxTerminalsPerSandbox int
	LogLevel               slog.Level
	LogFormat              string // "text" or "json"

	Local             bool
	Cloud             bool
	CloudUsername     string
	CloudPATFile      string
	CloudPollInterval time.Duration
	CloudKeepalive    time.Duration
	CloudIdleLimit    time.Duration
	WakeLocal         bool
	RunningOnly       bool
	WakeCloud         bool
	TLSCert           string
	TLSKey            string

	Rotate bool // token --rotate
	JSON   bool // list --json
	All    bool // list --all
}

// DefaultTokenFile is the token path when neither the flag nor its variable is set.
func DefaultTokenFile(configDir string) string {
	return filepath.Join(configDir, "sbx-ahp", "token")
}

// LockFile is the instance lock path. No flag or variable changes it.
func LockFile(configDir string) string {
	return filepath.Join(configDir, "sbx-ahp", "instance.lock")
}

// RuntimesFile remembers which local sandboxes can keep a process running.
func RuntimesFile(configDir string) string {
	return filepath.Join(configDir, "sbx-ahp", "runtimes.json")
}

// InstallationIDFile holds the id that scopes this installation's cloud processes.
func InstallationIDFile(configDir string) string {
	return filepath.Join(configDir, "sbx-ahp", "installation-id")
}

type fieldSet uint

const (
	fListen fieldSet = 1 << iota
	fAllowRemote
	fSandbox
	fAllowOrigin
	fTokenFile
	fSocket
	fPollInterval
	fMaxClients
	fMaxSessions
	fMaxTerminals
	fLogLevel
	fLogFormat
	fBackends // --local, --cloud and the cloud credentials
	fCloudTiming
	fWake
	fQueryToken
	fRotate
	fJSON
	fAll
	fTLS
)

const (
	serveFields = fListen | fAllowRemote | fSandbox | fAllowOrigin | fTokenFile | fSocket |
		fPollInterval | fMaxClients | fMaxSessions | fMaxTerminals | fLogLevel | fLogFormat |
		fBackends | fCloudTiming | fQueryToken | fWake | fTLS
	tokenFields = fTokenFile | fRotate
	listFields  = fSandbox | fSocket | fBackends | fJSON | fWake | fAll
)

// ParseServe parses the flags of `sbx-ahp serve`.
func ParseServe(args []string, env Env, usage io.Writer) (Config, error) {
	return parse("serve", serveFields, args, env, usage)
}

// ParseToken parses the flags of `sbx-ahp token`.
func ParseToken(args []string, env Env, usage io.Writer) (Config, error) {
	return parse("token", tokenFields, args, env, usage)
}

// ParseList parses the flags of `sbx-ahp list`.
func ParseList(args []string, env Env, usage io.Writer) (Config, error) {
	return parse("list", listFields, args, env, usage)
}

type listFlag struct {
	values []string
	set    bool
}

func (l *listFlag) String() string { return strings.Join(l.values, ",") }

func (l *listFlag) Set(v string) error {
	l.values = append(l.values, v)
	l.set = true
	return nil
}

// parser reads each setting from its flag when the flag was given, else from
// its environment variable.
type parser struct {
	fs     *flag.FlagSet
	fields fieldSet
	getenv func(string) string
	set    map[string]bool

	strings map[string]*string
	bools   map[string]*bool
	lists   map[string]*listFlag
	vars    map[string]string
}

func (p *parser) has(f fieldSet) bool { return p.fields&f != 0 }

func (p *parser) str(field fieldSet, name, variable, usage string) {
	if !p.has(field) {
		return
	}
	p.strings[name] = p.fs.String(name, "", usage)
	p.vars[name] = variable
}

func (p *parser) boolean(field fieldSet, name, variable, usage string, def bool) {
	if !p.has(field) {
		return
	}
	p.bools[name] = p.fs.Bool(name, def, usage)
	p.vars[name] = variable
}

func (p *parser) list(field fieldSet, name, variable, usage string) {
	if !p.has(field) {
		return
	}
	l := &listFlag{}
	p.fs.Var(l, name, usage)
	p.lists[name] = l
	p.vars[name] = variable
}

// value returns the raw setting and whether the subcommand takes it.
func (p *parser) value(name string) (string, bool) {
	s, ok := p.strings[name]
	if !ok {
		return "", false
	}
	if p.set[name] {
		return *s, true
	}
	return p.getenv(p.vars[name]), true
}

func (p *parser) boolValue(name string, def bool) (bool, error) {
	b, ok := p.bools[name]
	if !ok {
		return def, nil
	}
	if p.set[name] {
		return *b, nil
	}
	v := p.getenv(p.vars[name])
	if v == "" {
		return def, nil
	}
	parsed, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s %q: not a boolean", p.vars[name], v)
	}
	return parsed, nil
}

func (p *parser) listValue(name string) []string {
	l, ok := p.lists[name]
	if !ok {
		return nil
	}
	var raw []string
	if l.set {
		raw = l.values
	} else if v := p.getenv(p.vars[name]); v != "" {
		raw = strings.Split(v, ",")
	}
	var out []string
	for _, v := range raw {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func (p *parser) duration(name string, dst *time.Duration, minimum time.Duration) error {
	v, ok := p.value(name)
	if !ok || v == "" {
		return nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return fmt.Errorf("--%s %q: %w", name, v, err)
	}
	if d < minimum {
		return fmt.Errorf("--%s %s is below the minimum of %s", name, d, minimum)
	}
	*dst = d
	return nil
}

func (p *parser) count(name string, dst *int) error {
	v, ok := p.value(name)
	if !ok || v == "" {
		return nil
	}
	i, err := strconv.Atoi(v)
	if err != nil || i < 1 {
		return fmt.Errorf("--%s %q: must be a whole number of at least 1", name, v)
	}
	*dst = i
	return nil
}

func parse(name string, fields fieldSet, args []string, env Env, usage io.Writer) (Config, error) {
	getenv := env.Getenv
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	p := &parser{
		fs:      flag.NewFlagSet("sbx-ahp "+name, flag.ContinueOnError),
		fields:  fields,
		getenv:  getenv,
		set:     map[string]bool{},
		strings: map[string]*string{},
		bools:   map[string]*bool{},
		lists:   map[string]*listFlag{},
		vars:    map[string]string{},
	}
	p.fs.SetOutput(usage)

	p.str(fListen, "listen", "SBX_AHP_LISTEN", "listen address `HOST:PORT` (default "+DefaultListen+")")
	p.boolean(fAllowRemote, "allow-remote", "SBX_AHP_ALLOW_REMOTE", "permit a non-loopback listen address", false)
	p.boolean(fQueryToken, "allow-query-token", "SBX_AHP_ALLOW_QUERY_TOKEN", "also accept the token as the tkn query parameter, for clients such as VS Code that cannot set headers", false)
	p.list(fSandbox, "sandbox", "SBX_AHP_SANDBOXES", "expose only this sandbox `NAME_OR_ID`, optionally prefixed with local: or cloud: (repeatable)")
	p.list(fAllowOrigin, "allow-origin", "SBX_AHP_ALLOW_ORIGINS", "allow WebSocket upgrades from this `ORIGIN` (repeatable)")
	p.str(fTokenFile, "token-file", "SBX_AHP_TOKEN_FILE", "token file `PATH`")
	p.str(fSocket, "socket", "SBX_AHP_SOCKET", "local sandbox daemon socket `PATH`")
	p.str(fPollInterval, "poll-interval", "SBX_AHP_POLL_INTERVAL", "local catalog poll `DURATION` (default 2s, minimum 500ms)")
	p.str(fMaxClients, "max-clients", "SBX_AHP_MAX_CLIENTS", "maximum open connections `N` (default 8)")
	p.str(fMaxSessions, "max-sessions-per-sandbox", "SBX_AHP_MAX_SESSIONS_PER_SANDBOX", "maximum sessions per sandbox `N` (default 8)")
	p.str(fMaxTerminals, "max-terminals-per-sandbox", "SBX_AHP_MAX_TERMINALS_PER_SANDBOX", "maximum running terminals per sandbox `N` (default 4)")
	p.str(fLogLevel, "log-level", "SBX_AHP_LOG_LEVEL", "`LEVEL`: debug, info, warn or error (default info)")
	p.str(fLogFormat, "log-format", "SBX_AHP_LOG_FORMAT", "`FORMAT`: text or json (default text)")
	p.boolean(fBackends, "local", "SBX_AHP_LOCAL", "expose local sandboxes", true)
	p.boolean(fBackends, "cloud", "SBX_AHP_CLOUD", "also expose cloud sandboxes", false)
	p.str(fBackends, "cloud-username", "SBX_AHP_CLOUD_USERNAME", "Docker `USERNAME` for cloud sandboxes")
	p.str(fBackends, "cloud-pat-file", "SBX_AHP_CLOUD_PAT_FILE", "`PATH` of a file holding the Docker personal access token for cloud sandboxes")
	p.str(fCloudTiming, "cloud-poll-interval", "SBX_AHP_CLOUD_POLL_INTERVAL", "cloud catalog poll `DURATION` (default 10s, minimum 2s)")
	p.str(fCloudTiming, "cloud-keepalive", "SBX_AHP_CLOUD_KEEPALIVE", "deadline `DURATION` renewed on cloud sandboxes in use (default 30m, minimum 3m)")
	p.str(fCloudTiming, "cloud-idle-limit", "SBX_AHP_CLOUD_IDLE_LIMIT", "stop renewing a cloud sandbox after this `DURATION` without client actions (default 2h)")
	p.str(fTLS, "tls-cert", "SBX_AHP_TLS_CERT", "serve wss:// with the PEM certificate chain in `PATH` (needs --tls-key)")
	p.str(fTLS, "tls-key", "SBX_AHP_TLS_KEY", "`PATH` of the PEM private key for --tls-cert; only you may read it")
	p.boolean(fWake, "wake-local", "SBX_AHP_WAKE_LOCAL", "offer stopped local sandboxes whose kits name an ACP agent, and start them on first use", true)
	p.boolean(fWake, "running-only", "SBX_AHP_RUNNING_ONLY", "require a daemon that never starts a sandbox for a process request", false)
	p.boolean(fWake, "wake-cloud", "SBX_AHP_WAKE_CLOUD", "offer stopped cloud sandboxes whose kits name an ACP agent, and start them on first use", false)
	if p.has(fRotate) {
		p.bools["rotate"] = p.fs.Bool("rotate", false, "replace the token before printing it")
	}
	if p.has(fJSON) {
		p.bools["json"] = p.fs.Bool("json", false, "print JSON")
	}
	if p.has(fAll) {
		p.bools["all"] = p.fs.Bool("all", false, "also list sandboxes whose runtime cannot keep an agent running")
	}

	if err := p.fs.Parse(args); err != nil {
		return Config{}, err
	}
	if p.fs.NArg() > 0 {
		return Config{}, fmt.Errorf("unexpected argument %q", p.fs.Arg(0))
	}
	p.fs.Visit(func(f *flag.Flag) { p.set[f.Name] = true })

	c := Config{
		Listen:                 DefaultListen,
		TokenFile:              DefaultTokenFile(env.ConfigDir),
		PollInterval:           DefaultPollInterval,
		MaxClients:             8,
		MaxSessionsPerSandbox:  8,
		MaxTerminalsPerSandbox: 4,
		LogLevel:               slog.LevelInfo,
		LogFormat:              "text",
		Local:                  true,
		WakeLocal:              true,
		CloudPollInterval:      DefaultCloudPollInterval,
		CloudKeepalive:         DefaultCloudKeepalive,
		CloudIdleLimit:         DefaultCloudIdleLimit,
	}
	if b, ok := p.bools["rotate"]; ok {
		c.Rotate = *b
	}
	if b, ok := p.bools["all"]; ok {
		c.All = *b
	}
	if b, ok := p.bools["json"]; ok {
		c.JSON = *b
	}

	var err error
	if v, _ := p.value("listen"); v != "" {
		if _, _, err := net.SplitHostPort(v); err != nil {
			return Config{}, fmt.Errorf("--listen %q: %w", v, err)
		}
		c.Listen = v
	}
	if c.AllowRemote, err = p.boolValue("allow-remote", false); err != nil {
		return Config{}, err
	}
	if c.AllowQueryToken, err = p.boolValue("allow-query-token", false); err != nil {
		return Config{}, err
	}
	c.Sandboxes = p.listValue("sandbox")
	for _, o := range p.listValue("allow-origin") {
		n, err := NormalizeOrigin(o)
		if err != nil {
			return Config{}, fmt.Errorf("--allow-origin %q: %w", o, err)
		}
		c.AllowOrigins = append(c.AllowOrigins, n)
	}
	if v, _ := p.value("token-file"); v != "" {
		c.TokenFile = v
	}
	if p.has(fTokenFile) && env.ConfigDir == "" && !filepath.IsAbs(c.TokenFile) {
		return Config{}, errors.New("no token file: set --token-file or HOME")
	}
	c.Socket, _ = p.value("socket")
	if err := p.duration("poll-interval", &c.PollInterval, MinPollInterval); err != nil {
		return Config{}, err
	}
	for name, dst := range map[string]*int{
		"max-clients":               &c.MaxClients,
		"max-sessions-per-sandbox":  &c.MaxSessionsPerSandbox,
		"max-terminals-per-sandbox": &c.MaxTerminalsPerSandbox,
	} {
		if err := p.count(name, dst); err != nil {
			return Config{}, err
		}
	}
	if v, _ := p.value("log-level"); v != "" {
		switch strings.ToLower(v) {
		case "debug":
			c.LogLevel = slog.LevelDebug
		case "info":
			c.LogLevel = slog.LevelInfo
		case "warn":
			c.LogLevel = slog.LevelWarn
		case "error":
			c.LogLevel = slog.LevelError
		default:
			return Config{}, fmt.Errorf("--log-level %q: must be debug, info, warn or error", v)
		}
	}
	if v, _ := p.value("log-format"); v != "" {
		if v != "text" && v != "json" {
			return Config{}, fmt.Errorf("--log-format %q: must be text or json", v)
		}
		c.LogFormat = v
	}

	if p.has(fBackends) {
		if c.Local, err = p.boolValue("local", true); err != nil {
			return Config{}, err
		}
		if c.Cloud, err = p.boolValue("cloud", false); err != nil {
			return Config{}, err
		}
		c.CloudUsername, _ = p.value("cloud-username")
		c.CloudPATFile, _ = p.value("cloud-pat-file")
		if !c.Local && !c.Cloud {
			return Config{}, errors.New("--local=false needs --cloud: there is nothing to expose")
		}
		if c.Cloud && (c.CloudUsername == "" || c.CloudPATFile == "") {
			return Config{}, errors.New("--cloud needs --cloud-username and --cloud-pat-file")
		}
	}
	c.TLSCert, _ = p.value("tls-cert")
	c.TLSKey, _ = p.value("tls-key")
	if (c.TLSCert == "") != (c.TLSKey == "") {
		return Config{}, errors.New("--tls-cert and --tls-key go together")
	}
	if p.has(fWake) {
		if c.RunningOnly, err = p.boolValue("running-only", false); err != nil {
			return Config{}, err
		}
		if c.WakeLocal, err = p.boolValue("wake-local", true); err != nil {
			return Config{}, err
		}
		if c.WakeCloud, err = p.boolValue("wake-cloud", false); err != nil {
			return Config{}, err
		}
		if c.RunningOnly {
			if c.Cloud {
				return Config{}, errors.New("--running-only requires the local sandbox daemon")
			}
			c.WakeLocal = false
		}
	}
	if err := p.duration("cloud-poll-interval", &c.CloudPollInterval, MinCloudPollInterval); err != nil {
		return Config{}, err
	}
	if err := p.duration("cloud-keepalive", &c.CloudKeepalive, MinCloudKeepalive); err != nil {
		return Config{}, err
	}
	if err := p.duration("cloud-idle-limit", &c.CloudIdleLimit, MinCloudIdleLimit); err != nil {
		return Config{}, err
	}
	return c, nil
}

// NormalizeOrigin lowercases the scheme and host of a scheme://host[:port]
// origin and removes the scheme's default port. It is used for both the
// allowlist and the Origin header, so equal origins compare equal.
func NormalizeOrigin(origin string) (string, error) {
	u, err := url.Parse(origin)
	if err != nil {
		return "", err
	}
	if u.Scheme == "" || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return "", errors.New("must be scheme://host[:port]")
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == "http" || scheme == "ws") && port == "80" || (scheme == "https" || scheme == "wss") && port == "443" {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		return scheme + "://" + host + ":" + port, nil
	}
	return scheme + "://" + host, nil
}

// Resolver looks up the addresses of a host name.
type Resolver func(host string) ([]netip.Addr, error)

// ErrNotLoopback marks a listen address that needs --allow-remote.
var ErrNotLoopback = errors.New("is not a loopback address; add --allow-remote to listen on it")

// CheckListen enforces that the listen host is loopback unless allowRemote.
// A host name is loopback only if every address it resolves to is.
func CheckListen(listen string, allowRemote bool, resolve Resolver) error {
	if allowRemote {
		return nil
	}
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return err
	}
	if host == "" {
		return fmt.Errorf("an empty listen host %w", ErrNotLoopback)
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if !addr.Unmap().IsLoopback() {
			return fmt.Errorf("listen host %q %w", host, ErrNotLoopback)
		}
		return nil
	}
	addrs, err := resolve(host)
	if err != nil {
		return fmt.Errorf("resolve listen host %q: %w", host, err)
	}
	if len(addrs) == 0 {
		return fmt.Errorf("listen host %q resolves to no address", host)
	}
	for _, a := range addrs {
		if !a.Unmap().IsLoopback() {
			return fmt.Errorf("listen host %q resolves to %s, which %w", host, a, ErrNotLoopback)
		}
	}
	return nil
}
