package sbx_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cdupuis/sbx-ahp/internal/kitacp"
	"github.com/cdupuis/sbx-ahp/internal/sbx"
	"github.com/cdupuis/sbx-ahp/internal/testing/fakesbx"
)

func clients(t *testing.T, d *fakesbx.Daemon) map[string]sbx.Client {
	t.Helper()
	local, err := sbx.NewLocal(d.ServeUnix())
	if err != nil {
		t.Fatal(err)
	}
	srv := d.ServeTLS()
	cloud, err := sbx.NewCloud(sbx.CloudConfig{Tag: sbx.CloudTag("abc"), APIBaseURL: srv.URL, HTTPClient: srv.Client(), StaticToken: "t"})
	if err != nil {
		t.Fatal(err)
	}
	return map[string]sbx.Client{"local": local, "cloud": cloud}
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return c
}

func TestAdapter(t *testing.T) {
	d := fakesbx.New(t)
	d.AddSandbox(fakesbx.Sandbox{ID: "s1", Name: "one", Digests: []string{"sha256:b", "sha256:a"},
		Kits: map[string][]byte{"k": []byte("x: 1\n")}})
	d.AddSandbox(fakesbx.Sandbox{ID: "s2", Name: "two", Status: "stopped"})
	release := make(chan struct{}, 2)
	d.Programs = func(_ string, argv []string) fakesbx.Program {
		if argv[0] == "burst" {
			return func(p *fakesbx.Proc) int {
				_, _ = p.Stdout.Write([]byte("first\r\n"))
				<-release
				_, _ = p.Stdout.Write([]byte("second\r\n"))
				return 7
			}
		}
		if argv[0] == "cat" {
			return func(p *fakesbx.Proc) int {
				_, _ = io.Copy(p.Stdout, p.Stdin)
				_, _ = p.Stderr.Write([]byte("bye"))
				return 3
			}
		}
		return nil
	}
	for backend, c := range clients(t, d) {
		t.Run(backend, func(t *testing.T) {
			if c.Backend() != backend {
				t.Fatalf("Backend() = %q", c.Backend())
			}
			served, err := c.Features(ctx(t))
			if err != nil || !served["process.interact"] {
				t.Fatalf("features %v %v", served, err)
			}
			list, err := c.List(ctx(t))
			if err != nil || len(list) != 2 {
				t.Fatalf("list %v %v", list, err)
			}
			if list[0].Name != "one" || list[0].Status != sbx.StatusRunning || !slices.Equal(list[0].KitDigests, []string{"sha256:a", "sha256:b"}) {
				t.Fatalf("first sandbox %+v", list[0])
			}

			out, code, incomplete, err := c.Exec(ctx(t), "s1", kitacp.Argv(kitacp.KitRoot))
			if err != nil || code != 0 || incomplete {
				t.Fatalf("exec: %d %v %v", code, incomplete, err)
			}
			parsed, err := kitacp.Parse(out, kitacp.KitRoot)
			if err != nil || parsed.WorkingDir != "/work" || len(parsed.Kits) != 1 {
				t.Fatalf("discovery %+v %v", parsed, err)
			}
			if _, _, _, err := c.Exec(ctx(t), "s2", []string{"true"}); !errors.Is(err, sbx.ErrSandboxNotRunning) {
				t.Fatalf("exec in a stopped sandbox: %v", err)
			}

			p, err := c.Start(ctx(t), "s1", sbx.ProcessSpec{Argv: []string{"cat"}, Env: map[string]string{"A": "1"}, WorkingDir: "/w", Label: "test"})
			if err != nil {
				t.Fatal(err)
			}
			a, err := p.Attach(ctx(t))
			if err != nil {
				t.Fatal(err)
			}
			stdout, stderr := a.Streams()
			errOut := make(chan []byte)
			go func() { b, _ := io.ReadAll(stderr); errOut <- b }()
			if _, err := a.Stdin().Write([]byte("hello")); err != nil {
				t.Fatal(err)
			}
			a.Stdin().Close()
			got, _ := io.ReadAll(stdout)
			if string(got) != "hello" || string(<-errOut) != "bye" {
				t.Fatalf("stdout %q", got)
			}
			exit, err := a.Wait()
			if err != nil || exit.Code != 3 {
				t.Fatalf("exit %+v %v", exit, err)
			}
			a.Close()

			started := d.Started()
			last := started[len(started)-1]
			wantTag := sbx.LocalTag
			if backend == "cloud" {
				wantTag = "sbx-ahp-abc"
			}
			if last.Tag != wantTag || last.Env["A"] != "1" || last.WorkingDir != "/w" || last.Label != "test" || last.PTY {
				t.Fatalf("start request %+v", last)
			}

			shell, err := c.Start(ctx(t), "s1", sbx.ProcessSpec{Argv: []string{"burst"}, PTY: &sbx.TermSize{Rows: 24, Cols: 80}})
			if err != nil {
				t.Fatal(err)
			}
			running, err := c.TaggedRunning(ctx(t), "s1")
			if err != nil || len(running) != 1 || running[0].ID() != shell.ID() {
				t.Fatalf("tagged running %v %v", running, err)
			}
			sa, err := shell.Attach(ctx(t))
			if err != nil {
				t.Fatal(err)
			}
			if err := sa.Resize(sbx.TermSize{Rows: 30, Cols: 100}); err != nil {
				t.Fatal(err)
			}
			var buf bytes.Buffer
			sawFirst := false
			for chunk, err := range sa.Chunks() {
				if err != nil {
					t.Fatalf("chunks: %v", err)
				}
				if chunk.Stream != "pty" {
					t.Fatalf("stream %q", chunk.Stream)
				}
				buf.Write(chunk.Data)
				if !sawFirst && strings.Contains(buf.String(), "first") {
					sawFirst = true
					d.DropInteract(shell.ID())
					release <- struct{}{}
				}
			}
			if !strings.Contains(buf.String(), "first\r\nsecond\r\n") {
				t.Fatalf("pty output across a dropped connection %q", buf.String())
			}
			if exit, err := sa.Wait(); err != nil || exit.Code != 7 {
				t.Fatalf("shell exit %+v %v", exit, err)
			}
			sa.Close()

			if err := shell.Signal(ctx(t), sbx.SignalKill); err != nil {
				t.Fatal(err)
			}
			if got := d.Signals(); got[len(got)-1].Signal != "kill" {
				t.Fatalf("signals %v", got)
			}
			if err := c.RenewTimeout(ctx(t), "s1", 1800); err != nil {
				t.Fatal(err)
			}
		})
	}
	if got := d.Renewals("s1"); !slices.Equal(got, []int{1800, 1800}) {
		t.Fatalf("renewals %v", got)
	}
}
