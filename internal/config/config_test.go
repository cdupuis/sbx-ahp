package config

import (
	"errors"
	"io"
	"log/slog"
	"net/netip"
	"testing"
	"time"
)

func envOf(vars map[string]string) Env {
	return Env{Getenv: func(k string) string { return vars[k] }, ConfigDir: "/home/u/.config"}
}

func TestParseServeDefaults(t *testing.T) {
	c, err := ParseServe(nil, envOf(nil), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		Listen:                 "127.0.0.1:8765",
		TokenFile:              "/home/u/.config/sbx-ahp/token",
		PollInterval:           2 * time.Second,
		MaxClients:             8,
		MaxSessionsPerSandbox:  8,
		MaxTerminalsPerSandbox: 4,
		LogLevel:               slog.LevelInfo,
		LogFormat:              "text",
		Local:                  true,
		CloudPollInterval:      10 * time.Second,
		CloudKeepalive:         30 * time.Minute,
		CloudIdleLimit:         2 * time.Hour,
	}
	if !equalConfig(c, want) {
		t.Fatalf("got %+v\nwant %+v", c, want)
	}
}

func equalConfig(a, b Config) bool {
	return a.Listen == b.Listen && a.AllowRemote == b.AllowRemote && equalStrings(a.Sandboxes, b.Sandboxes) &&
		equalStrings(a.AllowOrigins, b.AllowOrigins) && a.TokenFile == b.TokenFile && a.Socket == b.Socket &&
		a.PollInterval == b.PollInterval && a.MaxClients == b.MaxClients &&
		a.MaxSessionsPerSandbox == b.MaxSessionsPerSandbox && a.MaxTerminalsPerSandbox == b.MaxTerminalsPerSandbox &&
		a.LogLevel == b.LogLevel && a.LogFormat == b.LogFormat && a.Local == b.Local && a.Cloud == b.Cloud &&
		a.CloudUsername == b.CloudUsername && a.CloudPATFile == b.CloudPATFile &&
		a.CloudPollInterval == b.CloudPollInterval && a.CloudKeepalive == b.CloudKeepalive &&
		a.CloudIdleLimit == b.CloudIdleLimit && a.Rotate == b.Rotate && a.JSON == b.JSON
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestFlagWinsOverVariable(t *testing.T) {
	env := envOf(map[string]string{
		"SBX_AHP_LISTEN":    "127.0.0.1:1",
		"SBX_AHP_SANDBOXES": "x, y",
		"SBX_AHP_LOG_LEVEL": "debug",
	})
	c, err := ParseServe([]string{"--listen", "127.0.0.1:2", "--sandbox", "a", "--sandbox", "b"}, env, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != "127.0.0.1:2" {
		t.Errorf("Listen = %q", c.Listen)
	}
	if !equalStrings(c.Sandboxes, []string{"a", "b"}) {
		t.Errorf("Sandboxes = %q", c.Sandboxes)
	}
	if c.LogLevel != slog.LevelDebug {
		t.Errorf("LogLevel = %v, want debug from the variable", c.LogLevel)
	}

	c, err = ParseServe(nil, env, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !equalStrings(c.Sandboxes, []string{"x", "y"}) {
		t.Errorf("Sandboxes from variable = %q", c.Sandboxes)
	}
}

func TestParseServeRejects(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		vars map[string]string
	}{
		{"bad listen", []string{"--listen", "nope"}, nil},
		{"poll below minimum", []string{"--poll-interval", "100ms"}, nil},
		{"poll unparsable", nil, map[string]string{"SBX_AHP_POLL_INTERVAL": "soon"}},
		{"max clients zero", []string{"--max-clients", "0"}, nil},
		{"max sessions text", []string{"--max-sessions-per-sandbox", "many"}, nil},
		{"max terminals variable zero", nil, map[string]string{"SBX_AHP_MAX_TERMINALS_PER_SANDBOX": "0"}},
		{"log level", []string{"--log-level", "loud"}, nil},
		{"log format", []string{"--log-format", "xml"}, nil},
		{"allow remote variable", nil, map[string]string{"SBX_AHP_ALLOW_REMOTE": "maybe"}},
		{"origin with path", []string{"--allow-origin", "https://a.example/x"}, nil},
		{"origin without scheme", []string{"--allow-origin", "a.example"}, nil},
		{"unknown flag", []string{"--nope"}, nil},
		{"positional", []string{"extra"}, nil},
		{"nothing to expose", []string{"--local=false"}, nil},
		{"cloud without credentials", []string{"--cloud"}, nil},
		{"cloud without pat", []string{"--cloud", "--cloud-username", "u"}, nil},
		{"cloud poll below minimum", []string{"--cloud-poll-interval", "1s"}, nil},
		{"keepalive below minimum", []string{"--cloud-keepalive", "1m"}, nil},
		{"idle limit below minimum", []string{"--cloud-idle-limit", "10s"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseServe(tc.args, envOf(tc.vars), io.Discard); err == nil {
				t.Fatal("no error")
			}
		})
	}
}

func TestParseAllowQueryToken(t *testing.T) {
	c, err := ParseServe([]string{"--allow-query-token"}, envOf(nil), io.Discard)
	if err != nil || !c.AllowQueryToken {
		t.Fatalf("flag: %v %v", c.AllowQueryToken, err)
	}
	c, err = ParseServe(nil, envOf(map[string]string{"SBX_AHP_ALLOW_QUERY_TOKEN": "true"}), io.Discard)
	if err != nil || !c.AllowQueryToken {
		t.Fatalf("variable: %v %v", c.AllowQueryToken, err)
	}
	if _, err := ParseToken([]string{"--allow-query-token"}, envOf(nil), io.Discard); err == nil {
		t.Fatal("token accepted --allow-query-token")
	}
}

func TestParseServeCloud(t *testing.T) {
	c, err := ParseServe([]string{"--local=false", "--cloud", "--cloud-username", "cd", "--cloud-pat-file", "/p",
		"--cloud-keepalive", "20m", "--cloud-idle-limit", "1h", "--cloud-poll-interval", "5s"}, envOf(nil), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.Local || !c.Cloud || c.CloudUsername != "cd" || c.CloudPATFile != "/p" ||
		c.CloudKeepalive != 20*time.Minute || c.CloudIdleLimit != time.Hour || c.CloudPollInterval != 5*time.Second {
		t.Fatalf("got %+v", c)
	}

	c, err = ParseServe(nil, envOf(map[string]string{
		"SBX_AHP_CLOUD": "1", "SBX_AHP_CLOUD_USERNAME": "cd", "SBX_AHP_CLOUD_PAT_FILE": "/p",
	}), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Local || !c.Cloud {
		t.Fatalf("got Local=%v Cloud=%v", c.Local, c.Cloud)
	}
}

func TestParseListAll(t *testing.T) {
	c, err := ParseList([]string{"--all"}, envOf(nil), io.Discard)
	if err != nil || !c.All {
		t.Fatalf("list --all: %v %v", c.All, err)
	}
	if _, err := ParseServe([]string{"--all"}, envOf(nil), io.Discard); err == nil {
		t.Fatal("serve accepted --all")
	}
}

func TestParseWake(t *testing.T) {
	c, err := ParseServe(nil, envOf(nil), io.Discard)
	if err != nil || !c.WakeLocal || c.WakeCloud {
		t.Fatalf("defaults: local %v cloud %v %v", c.WakeLocal, c.WakeCloud, err)
	}
	c, err = ParseList([]string{"--wake-local=false"}, envOf(map[string]string{"SBX_AHP_WAKE_CLOUD": "true"}), io.Discard)
	if err != nil || c.WakeLocal || !c.WakeCloud {
		t.Fatalf("set: local %v cloud %v %v", c.WakeLocal, c.WakeCloud, err)
	}
	if _, err := ParseToken([]string{"--wake-local"}, envOf(nil), io.Discard); err == nil {
		t.Fatal("token accepted --wake-local")
	}
}

func TestParseTokenAndList(t *testing.T) {
	c, err := ParseToken([]string{"--rotate", "--token-file", "/t"}, envOf(nil), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Rotate || c.TokenFile != "/t" {
		t.Fatalf("token: %+v", c)
	}
	if _, err := ParseToken([]string{"--listen", "127.0.0.1:1"}, envOf(nil), io.Discard); err == nil {
		t.Fatal("token accepted --listen")
	}
	c, err = ParseList([]string{"--json", "--sandbox", "a"}, envOf(map[string]string{"SBX_AHP_SOCKET": "/s"}), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !c.JSON || c.Socket != "/s" || !equalStrings(c.Sandboxes, []string{"a"}) {
		t.Fatalf("list: %+v", c)
	}
}

func TestNormalizeOrigin(t *testing.T) {
	for in, want := range map[string]string{
		"https://OK.example":     "https://ok.example",
		"HTTPS://ok.example:443": "https://ok.example",
		"https://ok.example:444": "https://ok.example:444",
		"http://ok.example:80/":  "http://ok.example",
		"http://[::1]:8080":      "http://[::1]:8080",
	} {
		got, err := NormalizeOrigin(in)
		if err != nil || got != want {
			t.Errorf("NormalizeOrigin(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"null", "https://u@a.example", "https://a.example?x", "https://a.example#f", ""} {
		if _, err := NormalizeOrigin(in); err == nil {
			t.Errorf("NormalizeOrigin(%q) accepted", in)
		}
	}
}

func TestCheckListen(t *testing.T) {
	resolve := func(host string) ([]netip.Addr, error) {
		switch host {
		case "localhost":
			return []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("::1")}, nil
		case "mixed":
			return []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("192.168.1.2")}, nil
		}
		return nil, errors.New("no such host")
	}
	for _, ok := range []string{"127.0.0.1:0", "127.1.2.3:80", "[::1]:8765", "localhost:8765"} {
		if err := CheckListen(ok, false, resolve); err != nil {
			t.Errorf("CheckListen(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"0.0.0.0:0", "[::]:0", ":8765", "192.168.1.2:1", "mixed:1", "[::ffff:192.168.1.2]:1"} {
		if err := CheckListen(bad, false, resolve); err == nil {
			t.Errorf("CheckListen(%q) accepted without --allow-remote", bad)
		}
		if err := CheckListen(bad, true, resolve); err != nil {
			t.Errorf("CheckListen(%q, allowRemote) = %v", bad, err)
		}
	}
	if err := CheckListen("0.0.0.0:0", false, resolve); !errors.Is(err, ErrNotLoopback) {
		t.Errorf("error %v does not match ErrNotLoopback", err)
	}
}
