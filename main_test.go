package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSplitRev(t *testing.T) {
	cases := []struct {
		in, base string
		rev      int
	}{
		{"2.6.5-4", "2.6.5", 4},
		{"2.6.5", "2.6.5", 0},
		{"2.6.5-4-1", "2.6.5-4", 1},
		{"1.2.3-alpha", "1.2.3-alpha", 0},
		{"v1", "v1", 0},
	}
	for _, c := range cases {
		if b, r := splitRev(c.in); b != c.base || r != c.rev {
			t.Errorf("splitRev(%q) = (%q,%d), want (%q,%d)", c.in, b, r, c.base, c.rev)
		}
	}
}

func TestResolveTargetOverride(t *testing.T) {
	root := t.TempDir()
	dir := writePack(t, root, "vast-csi-2.6.5-4", `{"name":"vast-csi","version":"2.6.5-4","layer":"addon","charts":["charts/x.tgz"]}`)
	src, err := readPack(dir)
	if err != nil {
		t.Fatal(err)
	}
	c := newClient(options{nameOverride: "vast-csi", versionOverride: "2.6.5-9", region: "us-east-2", profile: "p"})
	target, cleanup, err := c.resolveTarget(context.Background(), src)
	defer cleanup()
	if err != nil {
		t.Fatal(err)
	}
	if target.Version != "2.6.5-9" || filepath.Base(target.dir) != "vast-csi-2.6.5-9" {
		t.Fatalf("target = %+v", target)
	}
	b, _ := os.ReadFile(filepath.Join(target.dir, "pack.json"))
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m["version"] != "2.6.5-9" || m["name"] != "vast-csi" {
		t.Fatalf("pack.json not rewritten: %v", m)
	}
	if _, ok := m["charts"]; !ok {
		t.Fatalf("preserved field 'charts' lost after rewrite")
	}
}

func TestResolveTargetNoChange(t *testing.T) {
	root := t.TempDir()
	dir := writePack(t, root, "vast-csi-2.6.5-4", `{"name":"vast-csi","version":"2.6.5-4"}`)
	src, _ := readPack(dir)
	c := newClient(options{region: "us-east-2", profile: "p"})
	target, cleanup, err := c.resolveTarget(context.Background(), src)
	defer cleanup()
	if err != nil {
		t.Fatal(err)
	}
	if target.dir != src.dir {
		t.Fatalf("unchanged pack should reuse source dir, got %q", target.dir)
	}
}

func TestParseRegion(t *testing.T) {
	cases := map[string]string{
		"376129860391.dkr.ecr.us-east-2.amazonaws.com": "us-east-2",
		"211476615597.dkr.ecr.eu-west-2.amazonaws.com": "eu-west-2",
		"registry.spectrocloud.com":                    "",
		"":                                             "",
		"ecr":                                          "",
	}
	for in, want := range cases {
		if got := parseRegion(in); got != want {
			t.Errorf("parseRegion(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRedact(t *testing.T) {
	if got := redact("AKIAABCDEF"); got != "AKIA…" {
		t.Errorf("redact long = %q", got)
	}
	if got := redact("ab"); got != "****" {
		t.Errorf("redact short = %q", got)
	}
}

func writePack(t *testing.T, root, dirName, body string) string {
	t.Helper()
	dir := filepath.Join(root, dirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pack.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestReadPack(t *testing.T) {
	root := t.TempDir()

	good := writePack(t, root, "vast-csi-2.6.5-4", `{"name":"vast-csi","version":"2.6.5-4","layer":"addon"}`)
	p, err := readPack(good)
	if err != nil {
		t.Fatalf("readPack good: %v", err)
	}
	if p.Name != "vast-csi" || p.Version != "2.6.5-4" || p.Layer != "addon" {
		t.Fatalf("readPack got %+v", p)
	}

	// trailing slash is tolerated.
	if _, err := readPack(good + "/"); err != nil {
		t.Errorf("readPack trailing slash: %v", err)
	}

	// dir basename must equal <name>-<version>.
	bad := writePack(t, root, "wrong-name", `{"name":"vast-csi","version":"2.6.5-4"}`)
	if _, err := readPack(bad); err == nil || !strings.Contains(err.Error(), "basename") {
		t.Errorf("readPack mismatched basename: want basename error, got %v", err)
	}

	// missing fields.
	empty := writePack(t, root, "x-1", `{"name":"","version":""}`)
	_ = empty
	if _, err := readPack(filepath.Join(root, "x-1")); err == nil {
		t.Errorf("readPack empty name/version: want error")
	}

	// missing pack.json.
	if _, err := readPack(filepath.Join(root, "nope-1.0")); err == nil {
		t.Errorf("readPack missing dir: want error")
	}
}

func baseValidOpts() options {
	return options{
		profile:  "coaa",
		registry: "376129860391.dkr.ecr.us-east-2.amazonaws.com",
		region:   "us-east-2",
		skipSync: true,
		dirs:     []string{"x-1"},
	}
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*options)
		wantErr string
	}{
		{"profile ok", func(o *options) {}, ""},
		{"creds ok", func(o *options) { o.profile = ""; o.accessKeyID = "AKIA"; o.secretAccessKey = "s" }, ""},
		{"both auth", func(o *options) { o.accessKeyID = "AKIA"; o.secretAccessKey = "s" }, "not both"},
		{"no auth", func(o *options) { o.profile = "" }, "-profile OR"},
		{"creds missing secret", func(o *options) { o.profile = ""; o.accessKeyID = "AKIA" }, "requires -secret"},
		{"no registry", func(o *options) { o.registry = "" }, "-registry"},
		{"no dirs", func(o *options) { o.dirs = nil }, "no pack dirs"},
		{"sync needs key", func(o *options) { o.skipSync = false; o.regUID = "r" }, "palette-key"},
		{"sync ok", func(o *options) { o.skipSync = false; o.regUID = "r"; o.paletteKey = "k" }, ""},
		{"region from endpoint", func(o *options) { o.region = "" }, ""},
		{"harbor needs creds", func(o *options) { o.registryType = "harbor" }, "requires -username"},
		{"harbor ok", func(o *options) { o.registryType = "harbor"; o.username = "u"; o.password = "p" }, ""},
		{"zot ok", func(o *options) { o.registryType = "zot"; o.username = "u"; o.password = "p" }, ""},
		{"unknown type", func(o *options) { o.registryType = "ftp" }, "unknown -registry-type"},
		{"unparseable region", func(o *options) { o.registry = "harbor.example.com"; o.region = "" }, "could not parse region"},
		{"override multi dir", func(o *options) { o.nameOverride = "x"; o.dirs = []string{"a-1", "b-1"} }, "exactly one pack dir"},
		{"version + auto-rev", func(o *options) { o.versionOverride = "2.6.5-1"; o.autoRevision = true }, "mutually exclusive"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := baseValidOpts()
			tt.mutate(&o)
			err := o.validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("want no error, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("want error containing %q, got %v", tt.wantErr, err)
			}
		})
	}
}

func TestApplyEnvFallbacks(t *testing.T) {
	t.Run("env creds preferred when no flags", func(t *testing.T) {
		t.Setenv("AWS_ACCESS_KEY_ID", "AKIAENV")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "secretenv")
		t.Setenv("AWS_PROFILE", "envprofile")
		t.Setenv("PALETTE_KEY", "pk")
		o := options{}
		o.applyEnvFallbacks()
		if o.accessKeyID != "AKIAENV" || o.secretAccessKey != "secretenv" || o.paletteKey != "pk" {
			t.Fatalf("env fallbacks not applied: %+v", o)
		}
		if o.profile != "" {
			t.Fatalf("profile should stay empty when env creds present, got %q", o.profile)
		}
	})
	t.Run("env profile when no creds", func(t *testing.T) {
		t.Setenv("AWS_ACCESS_KEY_ID", "")
		t.Setenv("AWS_PROFILE", "envprofile")
		o := options{}
		o.applyEnvFallbacks()
		if o.profile != "envprofile" {
			t.Fatalf("want env profile, got %q", o.profile)
		}
	})
	t.Run("explicit flag wins over env", func(t *testing.T) {
		t.Setenv("AWS_ACCESS_KEY_ID", "AKIAENV")
		o := options{profile: "flagprofile"}
		o.applyEnvFallbacks()
		if o.profile != "flagprofile" || o.accessKeyID != "" {
			t.Fatalf("explicit profile flag should win: %+v", o)
		}
	})
	t.Run("palette-api: flag > env > default", func(t *testing.T) {
		t.Setenv("PALETTE_API", "https://palette.internal")
		env := options{}
		env.applyEnvFallbacks()
		if env.paletteAPI != "https://palette.internal" {
			t.Fatalf("env: %q", env.paletteAPI)
		}
		flagSet := options{paletteAPI: "https://explicit"}
		flagSet.applyEnvFallbacks()
		if flagSet.paletteAPI != "https://explicit" {
			t.Fatalf("flag should win over env: %q", flagSet.paletteAPI)
		}
	})
	t.Run("palette-api falls back to default", func(t *testing.T) {
		t.Setenv("PALETTE_API", "")
		o := options{}
		o.applyEnvFallbacks()
		if o.paletteAPI != defaultPaletteAPI {
			t.Fatalf("default: %q", o.paletteAPI)
		}
	})
}

func TestECRRegistryAuth(t *testing.T) {
	prof := newRegistry(options{registryType: registryECR, profile: "coaa", region: "us-east-2"}).(*ecrRegistry)
	if !contains(prof.awsArgs, "--profile") || !contains(prof.awsArgs, "coaa") || len(prof.awsEnv) != 0 {
		t.Fatalf("profile: args=%v env=%v", prof.awsArgs, prof.awsEnv)
	}
	if got := prof.syncPath("u"); got != "/v1/registries/oci/u/ecr/sync" {
		t.Fatalf("ecr syncPath = %s", got)
	}
	creds := newRegistry(options{accessKeyID: "AKIA", secretAccessKey: "s", sessionToken: "tok", region: "us-east-2"}).(*ecrRegistry)
	if contains(creds.awsArgs, "--profile") {
		t.Fatalf("creds must not use --profile: %v", creds.awsArgs)
	}
	if !contains(creds.awsEnv, "AWS_ACCESS_KEY_ID=AKIA") ||
		!contains(creds.awsEnv, "AWS_SECRET_ACCESS_KEY=s") ||
		!contains(creds.awsEnv, "AWS_SESSION_TOKEN=tok") {
		t.Fatalf("creds env missing: %v", creds.awsEnv)
	}
}

func TestBasicRegistry(t *testing.T) {
	for _, typ := range []string{registryHarbor, registryZot, "basic"} {
		r := newRegistry(options{registryType: typ, username: "u", password: "p"})
		b, ok := r.(*basicRegistry)
		if !ok {
			t.Fatalf("%s: got %T, want *basicRegistry", typ, r)
		}
		if got := b.syncPath("x"); got != "/v1/registries/oci/x/basic/sync" {
			t.Fatalf("%s syncPath = %s", typ, got)
		}
		if user, pass, _ := b.credentials(context.Background(), nil); user != "u" || pass != "p" {
			t.Fatalf("%s creds = %q/%q", typ, user, pass)
		}
		if err := b.ensureRepo(context.Background(), nil, "any/repo"); err != nil {
			t.Fatalf("%s ensureRepo: %v", typ, err)
		}
	}
}

func contains(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}

func TestFindValid(t *testing.T) {
	pc := packCatalog{}
	pc.Tags = []struct {
		Tag     string `json:"tag"`
		PackUID string `json:"packUid"`
	}{{Tag: "2.6.5-4", PackUID: "u1"}}
	pc.PackValues = []struct {
		PackUID string `json:"packUid"`
		Values  string `json:"values"`
	}{{PackUID: "u1", Values: "charts: {}"}}

	if ok, done := pc.findValid("2.6.5-4"); !ok || !done {
		t.Errorf("valid: ok=%v done=%v", ok, done)
	}
	if ok, done := pc.findValid("9.9.9"); ok || done {
		t.Errorf("absent: ok=%v done=%v", ok, done)
	}
	pc.PackValues[0].Values = "   "
	if ok, done := pc.findValid("2.6.5-4"); ok || !done {
		t.Errorf("empty values: ok=%v done=%v (want false,true)", ok, done)
	}
}

func TestTriggerSyncAndValidate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/ecr/sync"):
			if r.Header.Get("ApiKey") != "k" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/packs/vast-csi/"):
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"layer":"addon","tags":[{"tag":"2.6.5-4","packUid":"u1"}],"packValues":[{"packUid":"u1","values":"x"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newClient(options{paletteAPI: srv.URL, paletteKey: "k", regUID: "reg", region: "us-east-2", profile: "p"})
	ctx := context.Background()

	if err := c.triggerSync(ctx); err != nil {
		t.Fatalf("triggerSync: %v", err)
	}
	p := pack{Name: "vast-csi", Version: "2.6.5-4"}
	if err := c.validate(ctx, p, time.Now().Add(5*time.Second), &strings.Builder{}); err != nil {
		t.Fatalf("validate: %v", err)
	}

	// timeout path: a version that never appears, with a deadline already passed.
	missing := pack{Name: "vast-csi", Version: "0.0.0"}
	if err := c.validate(ctx, missing, time.Now().Add(-time.Second), &strings.Builder{}); err == nil {
		t.Fatalf("validate missing: want timeout error")
	}
}

func TestTriggerSyncBadStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	c := newClient(options{paletteAPI: srv.URL, paletteKey: "k", regUID: "reg", region: "us-east-2", profile: "p"})
	if err := c.triggerSync(context.Background()); err == nil {
		t.Fatalf("want error on HTTP 500")
	}
}
