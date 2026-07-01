package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// recordingRunner is an injectable runFunc that records calls and dispatches to a
// handler for canned output.
type recordingRunner struct {
	calls   []string
	handler func(name string, args []string, stdin string) (string, error)
}

func (r *recordingRunner) run(_ context.Context, stdin string, _ []string, name string, args ...string) (string, error) {
	r.calls = append(r.calls, name+" "+strings.Join(args, " "))
	if r.handler != nil {
		return r.handler(name, args, stdin)
	}
	return "", nil
}

func testOpts(t *testing.T) options {
	t.Helper()
	return options{
		registryType: registryECR, profile: "coaa", region: "us-east-2",
		registry: "376129860391.dkr.ecr.us-east-2.amazonaws.com",
		basePath: "b", orasConfig: filepath.Join(t.TempDir(), "auth.json"),
	}
}

func TestRealRun(t *testing.T) {
	ctx := context.Background()
	if out, err := realRun(ctx, "", nil, "echo", "hi"); err != nil || strings.TrimSpace(out) != "hi" {
		t.Fatalf("echo: %q %v", out, err)
	}
	if out, err := realRun(ctx, "piped", nil, "cat"); err != nil || out != "piped" {
		t.Fatalf("cat stdin: %q %v", out, err)
	}
	if out, err := realRun(ctx, "", []string{"FOO=bar"}, "sh", "-c", `printf %s "$FOO"`); err != nil || out != "bar" {
		t.Fatalf("env: %q %v", out, err)
	}
	if _, err := realRun(ctx, "", nil, "sh", "-c", "echo boom >&2; exit 3"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected error carrying stderr, got %v", err)
	}
}

func TestLogin(t *testing.T) {
	ecr := &recordingRunner{handler: func(name string, args []string, stdin string) (string, error) {
		switch {
		case name == "aws" && contains(args, "get-login-password"):
			return "ecrpw\n", nil
		case name == "oras" && contains(args, "login"):
			if stdin != "ecrpw" {
				return "", fmt.Errorf("bad stdin %q", stdin)
			}
			return "", nil
		}
		return "", fmt.Errorf("unexpected %s %v", name, args)
	}}
	c := newClient(testOpts(t))
	c.run = ecr.run
	if err := c.login(context.Background()); err != nil {
		t.Fatalf("ecr login: %v", err)
	}

	basic := &recordingRunner{handler: func(name string, args []string, stdin string) (string, error) {
		if name == "oras" && contains(args, "login") && stdin == "pw" {
			return "", nil
		}
		return "", fmt.Errorf("unexpected %s %v stdin=%q", name, args, stdin)
	}}
	c2 := newClient(options{registryType: registryHarbor, username: "u", password: "pw", registry: "h", orasConfig: filepath.Join(t.TempDir(), "a")})
	c2.run = basic.run
	if err := c2.login(context.Background()); err != nil {
		t.Fatalf("basic login: %v", err)
	}

	// credentials failure propagates.
	fail := &recordingRunner{handler: func(string, []string, string) (string, error) { return "", fmt.Errorf("no creds") }}
	c3 := newClient(testOpts(t))
	c3.run = fail.run
	if err := c3.login(context.Background()); err == nil {
		t.Fatal("want login error")
	}
	// oras login failure propagates.
	loginFail := &recordingRunner{handler: func(name string, args []string, _ string) (string, error) {
		if name == "oras" {
			return "", fmt.Errorf("denied")
		}
		return "pw", nil
	}}
	c4 := newClient(testOpts(t))
	c4.run = loginFail.run
	if err := c4.login(context.Background()); err == nil {
		t.Fatal("want oras login error")
	}
}

func TestPush(t *testing.T) {
	root := t.TempDir()
	dir := writePack(t, root, "vast-csi-2.6.5-4", `{"name":"vast-csi","version":"2.6.5-4"}`)
	src, _ := readPack(dir)
	rr := &recordingRunner{handler: func(name string, args []string, _ string) (string, error) { return "", nil }}
	c := newClient(testOpts(t))
	c.run = rr.run
	if err := c.push(context.Background(), src); err != nil {
		t.Fatalf("push: %v", err)
	}
	joined := strings.Join(rr.calls, "|")
	for _, want := range []string{"tar -czf", "aws --region us-east-2 --profile coaa ecr describe-repositories", "oras --registry-config", "push --disable-path-validation", "manifest fetch"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in:\n%s", want, joined)
		}
	}
}

func TestPushFailures(t *testing.T) {
	root := t.TempDir()
	dir := writePack(t, root, "x-1", `{"name":"x","version":"1"}`)
	src, _ := readPack(dir)
	cases := map[string]func(name string, args []string) (string, error){
		"tar fails": func(name string, _ []string) (string, error) {
			if name == "tar" {
				return "", fmt.Errorf("tar boom")
			}
			return "", nil
		},
		"repo create fails": func(name string, args []string) (string, error) {
			if name == "aws" && contains(args, "describe-repositories") {
				return "", fmt.Errorf("missing")
			}
			if name == "aws" && contains(args, "create-repository") {
				return "", fmt.Errorf("denied")
			}
			return "", nil
		},
		"oras push fails": func(name string, args []string) (string, error) {
			if name == "oras" && contains(args, "push") {
				return "", fmt.Errorf("push boom")
			}
			return "", nil
		},
		"manifest fetch fails": func(name string, args []string) (string, error) {
			if name == "oras" && contains(args, "manifest") {
				return "", fmt.Errorf("no manifest")
			}
			return "", nil
		},
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			handler := h
			rr := &recordingRunner{handler: func(n string, a []string, _ string) (string, error) { return handler(n, a) }}
			c := newClient(testOpts(t))
			c.run = rr.run
			if err := c.push(context.Background(), src); err == nil {
				t.Fatal("want error")
			}
		})
	}
}

func TestEcrRegistryMethods(t *testing.T) {
	e := newRegistry(options{registryType: registryECR, profile: "p", region: "r"}).(*ecrRegistry)
	ctx := context.Background()

	trim := func(_ context.Context, _ string, _ []string, _ string, args ...string) (string, error) {
		if contains(args, "get-login-password") {
			return "  pw\n", nil
		}
		return "", nil
	}
	if u, p, err := e.credentials(ctx, trim); err != nil || u != "AWS" || p != "pw" {
		t.Fatalf("credentials: %q %q %v", u, p, err)
	}
	if _, _, err := e.credentials(ctx, func(context.Context, string, []string, string, ...string) (string, error) {
		return "", fmt.Errorf("no aws")
	}); err == nil {
		t.Fatal("credentials want error")
	}

	// describe succeeds -> exists, no create.
	if err := e.ensureRepo(ctx, func(context.Context, string, []string, string, ...string) (string, error) { return "", nil }, "repo"); err != nil {
		t.Fatalf("ensureRepo exists: %v", err)
	}
	// describe fails -> create succeeds.
	if err := e.ensureRepo(ctx, func(_ context.Context, _ string, _ []string, _ string, args ...string) (string, error) {
		if contains(args, "describe-repositories") {
			return "", fmt.Errorf("missing")
		}
		return "", nil
	}, "repo"); err != nil {
		t.Fatalf("ensureRepo create: %v", err)
	}
	// create fails.
	if err := e.ensureRepo(ctx, func(context.Context, string, []string, string, ...string) (string, error) {
		return "", fmt.Errorf("boom")
	}, "repo"); err == nil {
		t.Fatal("ensureRepo want error")
	}
}

func TestRepoTagsAndNextRevision(t *testing.T) {
	ctx := context.Background()
	c := newClient(testOpts(t))

	c.run = func(context.Context, string, []string, string, ...string) (string, error) {
		return "2.6.5\n2.6.5-1\n2.6.5-4\nother-3\n", nil
	}
	tags, err := c.repoTags(ctx, "vast-csi")
	if err != nil || len(tags) != 4 {
		t.Fatalf("tags: %v %v", tags, err)
	}
	if next, _ := c.nextRevision(ctx, "vast-csi", "2.6.5"); next != "2.6.5-5" {
		t.Fatalf("next = %q", next)
	}
	if next, _ := c.nextRevision(ctx, "vast-csi", "9.9.9"); next != "9.9.9" {
		t.Fatalf("no-match base next = %q", next)
	}

	// missing repo -> empty tags -> bare base.
	c.run = func(context.Context, string, []string, string, ...string) (string, error) {
		return "", fmt.Errorf("oras: NAME_UNKNOWN: repository not found")
	}
	if tags, err := c.repoTags(ctx, "new"); err != nil || tags != nil {
		t.Fatalf("missing repo: %v %v", tags, err)
	}
	if next, _ := c.nextRevision(ctx, "new", "1.0"); next != "1.0" {
		t.Fatalf("missing repo next = %q", next)
	}

	// real error propagates.
	c.run = func(context.Context, string, []string, string, ...string) (string, error) {
		return "", fmt.Errorf("network down")
	}
	if _, err := c.repoTags(ctx, "x"); err == nil {
		t.Fatal("want repoTags error")
	}
	if _, err := c.nextRevision(ctx, "x", "1"); err == nil {
		t.Fatal("want nextRevision error")
	}
}

func TestResolveTargetAutoRevision(t *testing.T) {
	root := t.TempDir()
	dir := writePack(t, root, "vast-csi-2.6.5-4", `{"name":"vast-csi","version":"2.6.5-4"}`)
	src, _ := readPack(dir)
	opts := testOpts(t)
	opts.autoRevision = true
	c := newClient(opts)
	c.run = func(context.Context, string, []string, string, ...string) (string, error) { return "2.6.5-4\n", nil }

	target, cleanup, err := c.resolveTarget(context.Background(), src)
	defer cleanup()
	if err != nil || target.Version != "2.6.5-5" || filepath.Base(target.dir) != "vast-csi-2.6.5-5" {
		t.Fatalf("auto-rev target = %+v err=%v", target, err)
	}

	c.run = func(context.Context, string, []string, string, ...string) (string, error) {
		return "", fmt.Errorf("boom")
	}
	if _, _, err := c.resolveTarget(context.Background(), src); err == nil {
		t.Fatal("want auto-revision error")
	}
}

func TestParseFlags(t *testing.T) {
	o, ver, err := parseFlags([]string{"-registry", "r", "-profile", "p", "-reg-uid", "u", "-palette-key", "k", "d1", "d2"})
	if err != nil || ver {
		t.Fatalf("parse: %v %v", err, ver)
	}
	if o.registry != "r" || o.profile != "p" || o.regUID != "u" || o.paletteKey != "k" || len(o.dirs) != 2 {
		t.Fatalf("opts %+v", o)
	}
	if _, ver, _ := parseFlags([]string{"-version"}); !ver {
		t.Fatal("want version flag")
	}
	if _, _, err := parseFlags([]string{"-bad-flag"}); err == nil {
		t.Fatal("want parse error")
	}
}

// paletteServer returns an httptest server that accepts the sync and returns a
// valid catalog for vast-csi.
func paletteServer() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/sync"):
			w.WriteHeader(http.StatusAccepted)
		case strings.Contains(r.URL.Path, "/packs/vast-csi/"):
			_, _ = w.Write([]byte(`{"layer":"addon","tags":[{"tag":"2.6.5-4","packUid":"u1"}],"packValues":[{"packUid":"u1","values":"x"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func TestRunEndToEnd(t *testing.T) {
	orig := defaultRunner
	t.Cleanup(func() { defaultRunner = orig })
	defaultRunner = okRunner2

	srv := paletteServer()
	defer srv.Close()
	root := t.TempDir()
	writePack(t, root, "vast-csi-2.6.5-4", `{"name":"vast-csi","version":"2.6.5-4"}`)

	var out strings.Builder
	args := []string{
		"-registry", "376129860391.dkr.ecr.us-east-2.amazonaws.com", "-profile", "coaa",
		"-reg-uid", "reg", "-palette-key", "k", "-palette-api", srv.URL,
		"-oras-config", filepath.Join(root, "auth.json"),
		filepath.Join(root, "vast-csi-2.6.5-4"),
	}
	if err := run(context.Background(), args, &out); err != nil {
		t.Fatalf("run: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "OK — 1/1") {
		t.Fatalf("run output:\n%s", out.String())
	}
}

func okRunner2(_ context.Context, _ string, _ []string, name string, args ...string) (string, error) {
	if name == "aws" && contains(args, "get-login-password") {
		return "pw", nil
	}
	return "", nil
}

func TestRunVersionAndErrors(t *testing.T) {
	var out strings.Builder
	if err := run(context.Background(), []string{"-version"}, &out); err != nil || !strings.Contains(out.String(), "packsync") {
		t.Fatalf("version: %v %q", err, out.String())
	}
	if err := run(context.Background(), []string{"-nope"}, io.Discard); err == nil {
		t.Fatal("want flag error")
	}
	if err := run(context.Background(), []string{"-profile", "p", "dir"}, io.Discard); err == nil {
		t.Fatal("want validate error")
	}
	// bad pack dir (skip-sync so no palette needed).
	err := run(context.Background(), []string{"-registry", "e.dkr.ecr.us-east-2.amazonaws.com", "-profile", "p", "-skip-sync", "/no-such-1.0"}, io.Discard)
	if err == nil {
		t.Fatal("want readPack error")
	}
}

func TestRunFailureBranches(t *testing.T) {
	root := t.TempDir()
	writePack(t, root, "x-1", `{"name":"x","version":"1"}`)
	dir := filepath.Join(root, "x-1")
	base := []string{"-registry", "e.dkr.ecr.us-east-2.amazonaws.com", "-profile", "p"}

	t.Run("login fails", func(t *testing.T) {
		orig := defaultRunner
		t.Cleanup(func() { defaultRunner = orig })
		defaultRunner = func(context.Context, string, []string, string, ...string) (string, error) {
			return "", fmt.Errorf("no login")
		}
		if err := run(context.Background(), append(base, "-skip-sync", dir), io.Discard); err == nil {
			t.Fatal("want login error")
		}
	})

	t.Run("push fails", func(t *testing.T) {
		orig := defaultRunner
		t.Cleanup(func() { defaultRunner = orig })
		defaultRunner = func(_ context.Context, _ string, _ []string, name string, args ...string) (string, error) {
			if name == "oras" && contains(args, "push") {
				return "", fmt.Errorf("push denied")
			}
			return okRunner2(context.Background(), "", nil, name, args...)
		}
		if err := run(context.Background(), append(base, "-skip-sync", dir), io.Discard); err == nil {
			t.Fatal("want push failure")
		}
	})

	t.Run("resolve fails", func(t *testing.T) {
		orig := defaultRunner
		t.Cleanup(func() { defaultRunner = orig })
		defaultRunner = func(_ context.Context, _ string, _ []string, name string, args ...string) (string, error) {
			if name == "oras" && contains(args, "repo") {
				return "", fmt.Errorf("tags boom")
			}
			return okRunner2(context.Background(), "", nil, name, args...)
		}
		if err := run(context.Background(), append(base, "-skip-sync", "-auto-revision", dir), io.Discard); err == nil {
			t.Fatal("want resolve failure")
		}
	})

	t.Run("sync trigger fails", func(t *testing.T) {
		orig := defaultRunner
		t.Cleanup(func() { defaultRunner = orig })
		defaultRunner = okRunner2
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()
		args := append([]string{}, base...)
		args = append(args, "-reg-uid", "r", "-palette-key", "k", "-palette-api", srv.URL, dir)
		if err := run(context.Background(), args, io.Discard); err == nil {
			t.Fatal("want sync trigger error")
		}
	})

	t.Run("validate times out", func(t *testing.T) {
		orig := defaultRunner
		t.Cleanup(func() { defaultRunner = orig })
		defaultRunner = okRunner2
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/sync") {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			w.WriteHeader(http.StatusNotFound) // pack never appears
		}))
		defer srv.Close()
		args := append([]string{}, base...)
		args = append(args, "-reg-uid", "r", "-palette-key", "k", "-palette-api", srv.URL, "-sync-timeout", "1ms", dir)
		if err := run(context.Background(), args, io.Discard); err == nil {
			t.Fatal("want validate timeout error")
		}
	})
}
