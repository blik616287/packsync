package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRealMain(t *testing.T) {
	var out, errOut strings.Builder
	if code := realMain([]string{"-profile", "p", "dir"}, &out, &errOut); code != 1 {
		t.Fatalf("error path: want exit 1, got %d", code)
	}
	if !strings.Contains(errOut.String(), "packsync:") {
		t.Fatalf("stderr missing prefix: %q", errOut.String())
	}
	var o2, e2 strings.Builder
	if code := realMain([]string{"-version"}, &o2, &e2); code != 0 {
		t.Fatalf("success path: want exit 0, got %d", code)
	}
}

func TestDesc(t *testing.T) {
	if d := newRegistry(options{registryType: registryECR, profile: "coaa", region: "r"}).desc(); d != "ecr profile coaa" {
		t.Fatalf("ecr profile desc: %q", d)
	}
	if d := newRegistry(options{registryType: registryECR, accessKeyID: "AKIAEXAMPLE", region: "r"}).desc(); !strings.HasPrefix(d, "ecr access-key AKIA") {
		t.Fatalf("ecr access-key desc: %q", d)
	}
	if d := newRegistry(options{registryType: registryHarbor, username: "u"}).desc(); d != "harbor user u" {
		t.Fatalf("harbor desc: %q", d)
	}
}

func TestStagePackErrors(t *testing.T) {
	// copyTree fails: source dir doesn't exist.
	if _, _, err := stagePack(pack{Name: "x", Version: "1", dir: "/no-such-dir-xyz"}, "x", "2"); err == nil {
		t.Fatal("want copyTree error")
	}
	// rewritePackJSON fails: staged pack.json is invalid JSON.
	root := t.TempDir()
	dir := filepath.Join(root, "x-1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pack.json"), []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := stagePack(pack{Name: "x", Version: "1", dir: dir}, "x", "2"); err == nil {
		t.Fatal("want rewritePackJSON error")
	}
}

func TestRewritePackJSONErrors(t *testing.T) {
	if err := rewritePackJSON("/no/such/pack.json", "n", "v"); err == nil {
		t.Fatal("want read error")
	}
	root := t.TempDir()
	p := filepath.Join(root, "pack.json")
	if err := os.WriteFile(p, []byte("{bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := rewritePackJSON(p, "n", "v"); err == nil {
		t.Fatal("want unmarshal error")
	}
}

func TestCopyTreeError(t *testing.T) {
	if err := copyTree("/no-such-src-xyz", t.TempDir()); err == nil {
		t.Fatal("want walk error")
	}
}

func TestPaletteReqErrors(t *testing.T) {
	c := newClient(options{paletteAPI: "http://x", registryType: registryECR, profile: "p", region: "r"})
	// invalid method -> http.NewRequestWithContext fails.
	if _, _, err := c.paletteReq(context.Background(), "IN VALID", "/x"); err == nil {
		t.Fatal("want request-build error")
	}
	// unreachable endpoint -> Do fails (surfaced via triggerSync).
	c2 := newClient(options{paletteAPI: "http://127.0.0.1:1", regUID: "r", registryType: registryECR, profile: "p", region: "r"})
	if err := c2.triggerSync(context.Background()); err == nil {
		t.Fatal("want Do error")
	}
}

func TestValidateEmptyValues(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"tags":[{"tag":"1","packUid":"u"}],"packValues":[{"packUid":"u","values":""}]}`))
	}))
	defer srv.Close()
	c := newClient(options{paletteAPI: srv.URL, paletteKey: "k", regUID: "r", registryType: registryECR, profile: "p", region: "r"})
	err := c.validate(context.Background(), pack{Name: "vast-csi", Version: "1"}, time.Now().Add(time.Second), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "EMPTY") {
		t.Fatalf("want EMPTY error, got %v", err)
	}
}

func TestValidateBadJSONThenTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("not json"))
	}))
	defer srv.Close()
	c := newClient(options{paletteAPI: srv.URL, paletteKey: "k", regUID: "r", registryType: registryECR, profile: "p", region: "r"})
	if err := c.validate(context.Background(), pack{Name: "vast-csi", Version: "1"}, time.Now().Add(2*time.Millisecond), io.Discard); err == nil {
		t.Fatal("want timeout after unparseable catalog")
	}
}
