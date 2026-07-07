// Command packsync pushes Helm-based Palette packs to an OCI registry (ECR or a
// basic-auth registry like Harbor/zot), triggers the Palette registry sync, and
// validates that each pack landed in the Palette catalog.
//
// Given registry push credentials, an OCI endpoint, and Palette API creds for the
// registry, it performs the round trip:
//
//  1. oras-login to the registry (ECR: via `aws ecr get-login-password`;
//     Harbor/zot: username/password)
//  2. per pack dir: tar it, ensure the repo, `oras push`, verify the manifest
//  3. trigger the registry sync once (Palette /ecr/sync or /basic/sync)
//  4. poll the Palette catalog until each pack version appears with non-empty values
//
// Pack directories must be named exactly "<name>-<version>" (matching pack.json);
// Palette's scanner keys off that name. Versioning can be overridden per pack
// (-pack-name/-pack-version) or auto-incremented (-auto-revision).
//
// It shells out to `aws` (ECR only) and `oras`, which must be on PATH.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// version is overridden at build time via -ldflags "-X main.version=...".
var version = "dev"

const (
	defaultBasePath   = "spectro-packs/spectro-packs/archive"
	defaultPaletteAPI = "https://api.spectrocloud.com"
	httpTimeout       = 60 * time.Second
	cmdTimeout        = 10 * time.Minute
	pollInterval      = 10 * time.Second
)

type options struct {
	registryType    string
	profile         string
	accessKeyID     string
	secretAccessKey string
	sessionToken    string
	username        string
	password        string
	registry        string
	region          string
	basePath        string
	paletteAPI      string
	paletteKey      string
	regUID          string
	orasConfig      string
	syncTimeout     time.Duration
	skipSync        bool
	nameOverride    string
	versionOverride string
	autoRevision    bool
	dirs            []string
}

func main() {
	os.Exit(realMain(os.Args[1:], os.Stdout, os.Stderr))
}

// realMain runs the CLI and returns a process exit code (testable; main only
// wires it to os.Exit).
func realMain(args []string, out, errOut io.Writer) int {
	if err := run(context.Background(), args, out); err != nil {
		fmt.Fprintln(errOut, "packsync:", err)
		return 1
	}
	return 0
}

// run is the testable entry point: it parses args and drives the workflow.
func run(ctx context.Context, args []string, out io.Writer) error {
	opts, showVersion, err := parseFlags(args)
	if err != nil {
		return err
	}
	if showVersion {
		fmt.Fprintln(out, "packsync", version)
		return nil
	}
	if err := opts.validate(); err != nil {
		return err
	}

	packs := make([]pack, 0, len(opts.dirs))
	for _, d := range opts.dirs {
		p, err := readPack(d)
		if err != nil {
			return err
		}
		packs = append(packs, p)
	}

	cli := newClient(opts)

	fmt.Fprintf(out, "registry %s (%s)\n", opts.registry, cli.reg.desc())
	fmt.Fprintf(out, "base path %s | palette %s reg=%s\n", opts.basePath, opts.paletteAPI, opts.regUID)
	if err := os.MkdirAll(filepath.Dir(opts.orasConfig), 0o700); err != nil {
		return fmt.Errorf("prepare oras config dir: %w", err)
	}
	if err := cli.login(ctx); err != nil {
		return err
	}

	pushed, failed := cli.pushAll(ctx, packs, out)
	if !opts.skipSync && len(pushed) > 0 {
		validateFailed, err := cli.syncAndValidate(ctx, pushed, out)
		if err != nil {
			return err
		}
		failed = append(failed, validateFailed...)
	}

	fmt.Fprintln(out)
	if len(failed) > 0 {
		return fmt.Errorf("%d/%d packs failed: %s", len(failed), len(packs), strings.Join(failed, ", "))
	}
	fmt.Fprintf(out, "OK — %d/%d packs pushed + synced + validated\n", len(packs), len(packs))
	return nil
}

// pushAll resolves + pushes each pack, returning those that landed and the refs
// of any that failed to resolve or push.
func (c *client) pushAll(ctx context.Context, packs []pack, out io.Writer) (pushed []pack, failed []string) {
	fmt.Fprintln(out, "\n== push ==")
	pushed = make([]pack, 0, len(packs))
	for _, src := range packs {
		target, cleanup, err := c.resolveTarget(ctx, src)
		if err != nil {
			fmt.Fprintf(out, "%s\n  RESOLVE FAILED: %v\n", src.ref(), err)
			failed = append(failed, src.ref())
			continue
		}
		fmt.Fprintf(out, "%s", target.ref())
		if target.Name != src.Name || target.Version != src.Version {
			fmt.Fprintf(out, "  (from %s)", src.ref())
		}
		fmt.Fprintln(out)
		if err := c.push(ctx, target); err != nil {
			fmt.Fprintf(out, "  PUSH FAILED: %v\n", err)
			cleanup()
			failed = append(failed, target.ref())
			continue
		}
		cleanup()
		fmt.Fprintf(out, "  pushed + verified  %s\n", c.ociRef(target))
		pushed = append(pushed, target)
	}
	return pushed, failed
}

// syncAndValidate triggers the registry sync once, then polls the catalog for each
// pushed pack. A sync-trigger failure is fatal (returned); per-pack validation
// failures are collected and returned as refs.
func (c *client) syncAndValidate(ctx context.Context, pushed []pack, out io.Writer) ([]string, error) {
	fmt.Fprintln(out, "\n== sync ==")
	if err := c.triggerSync(ctx); err != nil {
		return nil, err
	}
	fmt.Fprintf(out, "sync triggered; validating (timeout %s)...\n", c.opts.syncTimeout)
	deadline := time.Now().Add(c.opts.syncTimeout)
	var failed []string
	for _, p := range pushed {
		if err := c.validate(ctx, p, deadline, out); err != nil {
			fmt.Fprintf(out, "  %v\n", err)
			failed = append(failed, p.ref())
		}
	}
	return failed, nil
}

func parseFlags(args []string) (options, bool, error) {
	var o options
	var showVersion bool
	fs := flag.NewFlagSet("packsync", flag.ContinueOnError)
	fs.StringVar(&o.registryType, "registry-type", registryECR, "registry backend: ecr | harbor | zot | basic")
	fs.StringVar(&o.profile, "profile", "", "[ecr] AWS profile (mutually exclusive with -access-key-id; or AWS_PROFILE)")
	fs.StringVar(&o.accessKeyID, "access-key-id", "", "[ecr] AWS access key ID (mutually exclusive with -profile; or AWS_ACCESS_KEY_ID)")
	fs.StringVar(&o.secretAccessKey, "secret-access-key", "", "[ecr] AWS secret access key (or AWS_SECRET_ACCESS_KEY)")
	fs.StringVar(&o.sessionToken, "session-token", "", "[ecr] AWS session token, optional (or AWS_SESSION_TOKEN)")
	fs.StringVar(&o.username, "username", "", "[harbor/zot] registry username (or REGISTRY_USERNAME)")
	fs.StringVar(&o.password, "password", "", "[harbor/zot] registry password (or REGISTRY_PASSWORD)")
	fs.StringVar(&o.registry, "registry", "", "OCI endpoint, e.g. 376129860391.dkr.ecr.us-east-2.amazonaws.com or harbor.example.com (required)")
	fs.StringVar(&o.region, "region", "", "[ecr] AWS region (default: parsed from -registry)")
	fs.StringVar(&o.basePath, "base-path", defaultBasePath, "registry repo prefix Palette scans (repo = <base-path>/<packName>)")
	fs.StringVar(&o.paletteAPI, "palette-api", "", fmt.Sprintf("Palette API base URL (or PALETTE_API; default %s)", defaultPaletteAPI))
	fs.StringVar(&o.paletteKey, "palette-key", "", "Palette API key (or PALETTE_KEY; required unless -skip-sync)")
	fs.StringVar(&o.regUID, "reg-uid", "", "Palette OCI registry UID to sync (required unless -skip-sync)")
	fs.StringVar(&o.orasConfig, "oras-config", filepath.Join(userHome(), ".oras", "packsync-auth.json"), "oras auth config path")
	fs.DurationVar(&o.syncTimeout, "sync-timeout", 6*time.Minute, "max wait for a pack to appear in the Palette catalog")
	fs.BoolVar(&o.skipSync, "skip-sync", false, "push + verify only; skip Palette sync + validate")
	fs.StringVar(&o.nameOverride, "pack-name", "", "override the pack name (single pack dir only)")
	fs.StringVar(&o.versionOverride, "pack-version", "", "override the full version, e.g. 2.6.5-7 (single pack dir only)")
	fs.BoolVar(&o.autoRevision, "auto-revision", false, "push the next unused revision <base>-<N+1> from existing registry tags")
	fs.BoolVar(&showVersion, "version", false, "print packsync version and exit")
	if err := fs.Parse(args); err != nil {
		return options{}, false, err
	}
	o.applyEnvFallbacks()
	o.dirs = fs.Args()
	return o, showVersion, nil
}

// applyEnvFallbacks fills unset creds/config from the environment (keeping secrets
// out of argv). Precedence is explicit flag > env > built-in default; env creds
// are preferred over a profile.
func (o *options) applyEnvFallbacks() {
	if o.paletteKey == "" {
		o.paletteKey = os.Getenv("PALETTE_KEY")
	}
	if o.paletteAPI == "" {
		o.paletteAPI = os.Getenv("PALETTE_API")
	}
	if o.paletteAPI == "" {
		o.paletteAPI = defaultPaletteAPI
	}
	if o.username == "" {
		o.username = os.Getenv("REGISTRY_USERNAME")
	}
	if o.password == "" {
		o.password = os.Getenv("REGISTRY_PASSWORD")
	}
	if o.profile == "" && o.accessKeyID == "" {
		if k := os.Getenv("AWS_ACCESS_KEY_ID"); k != "" {
			o.accessKeyID = k
		} else if p := os.Getenv("AWS_PROFILE"); p != "" {
			o.profile = p
		}
	}
	if o.secretAccessKey == "" {
		o.secretAccessKey = os.Getenv("AWS_SECRET_ACCESS_KEY")
	}
	if o.sessionToken == "" {
		o.sessionToken = os.Getenv("AWS_SESSION_TOKEN")
	}
}

func (o *options) validate() error {
	if o.registry == "" {
		return errors.New("required: -registry (OCI endpoint)")
	}
	if !validRegistryType(o.registryType) {
		return fmt.Errorf("unknown -registry-type %q (want one of: %s)", o.registryType, strings.Join(registryTypes, ", "))
	}
	if err := o.validateAuth(); err != nil {
		return err
	}
	if !o.skipSync && (o.paletteKey == "" || o.regUID == "") {
		return errors.New("required for sync: -palette-key (or PALETTE_KEY) and -reg-uid (or pass -skip-sync)")
	}
	if len(o.dirs) == 0 {
		return errors.New("no pack dirs given (each must be named <name>-<version>)")
	}
	return o.validateVersioning()
}

// validateAuth checks the credentials for the selected registry backend.
func (o *options) validateAuth() error {
	if isBasicType(o.registryType) {
		if o.username == "" || o.password == "" {
			return fmt.Errorf("registry-type %s requires -username and -password (or REGISTRY_USERNAME/REGISTRY_PASSWORD)", o.registryType)
		}
		return nil
	}
	return o.validateECRAuth()
}

// validateVersioning checks the -pack-name/-pack-version/-auto-revision combination.
func (o *options) validateVersioning() error {
	if (o.nameOverride != "" || o.versionOverride != "") && len(o.dirs) > 1 {
		return errors.New("-pack-name/-pack-version require exactly one pack dir")
	}
	if o.versionOverride != "" && o.autoRevision {
		return errors.New("-pack-version and -auto-revision are mutually exclusive")
	}
	return nil
}

// validateECRAuth checks the ECR auth options and resolves the region.
func (o *options) validateECRAuth() error {
	switch {
	case o.profile != "" && o.accessKeyID != "":
		return errors.New("set either -profile OR -access-key-id/-secret-access-key, not both")
	case o.profile != "":
	case o.accessKeyID != "":
		if o.secretAccessKey == "" {
			return errors.New("-access-key-id requires -secret-access-key (or AWS_SECRET_ACCESS_KEY)")
		}
	default:
		return errors.New("ecr requires -profile OR -access-key-id + -secret-access-key")
	}
	if o.region == "" {
		if o.region = parseRegion(o.registry); o.region == "" {
			return fmt.Errorf("could not parse region from -registry %q; pass -region", o.registry)
		}
	}
	return nil
}

// parseRegion extracts the region from an ECR endpoint
// (<account>.dkr.ecr.<region>.amazonaws.com).
func parseRegion(endpoint string) string {
	parts := strings.Split(endpoint, ".")
	for i, s := range parts {
		if s == "ecr" && i+1 < len(parts) {
			return parts[i+1]
		}
	}
	return ""
}

func userHome() string {
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return os.TempDir()
}

func redact(s string) string {
	if len(s) <= 4 {
		return "****"
	}
	return s[:4] + "…"
}

// pack is the subset of pack.json packsync needs, plus its source dir.
type pack struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Layer   string `json:"layer"`
	dir     string
}

func (p pack) ref() string { return p.Name + ":" + p.Version }

func readPack(dir string) (pack, error) {
	dir = strings.TrimRight(dir, "/")
	b, err := os.ReadFile(filepath.Join(dir, "pack.json"))
	if err != nil {
		return pack{}, fmt.Errorf("read pack: %w", err)
	}
	var p pack
	if err := json.Unmarshal(b, &p); err != nil {
		return pack{}, fmt.Errorf("%s/pack.json: %w", dir, err)
	}
	if p.Name == "" || p.Version == "" {
		return pack{}, fmt.Errorf("%s/pack.json: missing name or version", dir)
	}
	if want := p.Name + "-" + p.Version; filepath.Base(dir) != want {
		return pack{}, fmt.Errorf("%s: dir basename must be %q (Palette keys off <name>-<version>)", dir, want)
	}
	p.dir = dir
	return p, nil
}

// client bundles config, the http client, the registry backend, and the command
// runner (injectable for tests).
type client struct {
	opts options
	http *http.Client
	reg  registry
	run  runFunc
}

func newClient(opts options) *client {
	return &client{opts: opts, http: &http.Client{Timeout: httpTimeout}, reg: newRegistry(opts), run: defaultRunner}
}

func (c *client) ociRef(p pack) string {
	return fmt.Sprintf("%s/%s/%s:%s", c.opts.registry, c.opts.basePath, p.Name, p.Version)
}

// runFunc runs a command (optionally with stdin + extra env) and returns stdout.
// It is a client field so tests can inject a fake instead of shelling out.
type runFunc func(ctx context.Context, stdin string, env []string, name string, args ...string) (string, error)

// defaultRunner is the real exec-based runner used outside tests.
var defaultRunner runFunc = realRun

// realRun runs a command with a timeout, returning stdout and enriching errors
// with stderr.
func realRun(ctx context.Context, stdin string, env []string, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, cmdTimeout)
	defer cancel()
	var out, errb bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

func (c *client) oras(ctx context.Context, args ...string) (string, error) {
	full := append([]string{"--registry-config", c.opts.orasConfig}, args...)
	return c.run(ctx, "", nil, "oras", full...)
}

// login authenticates oras to the registry using the backend's credentials.
func (c *client) login(ctx context.Context) error {
	user, pass, err := c.reg.credentials(ctx, c.run)
	if err != nil {
		return err
	}
	if _, err := c.run(ctx, pass, nil, "oras", "login", "--username", user, "--password-stdin",
		"--registry-config", c.opts.orasConfig, c.opts.registry); err != nil {
		return fmt.Errorf("oras login %s: %w", c.opts.registry, err)
	}
	return nil
}

// push tars the pack, ensures the repo, pushes it, and verifies the manifest.
// The OCI layer title must be the bare "<name>-<version>.tar.gz"; Palette's
// scanner keys off it, so tar the dir at the archive root and push by bare name.
func (c *client) push(ctx context.Context, p pack) error {
	repo := c.opts.basePath + "/" + p.Name
	ref := c.ociRef(p)
	// The OCI layer title is exactly the file arg given to `oras push`. It MUST be
	// the BARE "<name>-<version>.tar.gz": Palette pulls packs with oras path-traversal
	// protection, which REJECTS any absolute/escaping title (e.g. "/tmp/vast-csi-
	// 2.6.5-4.tar.gz" -> "path traversal disallowed"). That makes the pack undownloadable
	// and DEADLOCKS the cluster reconcile (the profile install never advances past the
	// layer). So push from the tarball's own dir with the bare name — never an absolute
	// path, and never mask it with --disable-path-validation (that only defers the failure
	// to the puller). Palette's pack scanner also keys off this bare title.
	base := p.Name + "-" + p.Version + ".tar.gz"
	dir, err := os.MkdirTemp("", "packsync-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if _, err := c.run(ctx, "", nil, "tar", "-czf", filepath.Join(dir, base), "-C", filepath.Dir(p.dir), filepath.Base(p.dir)); err != nil {
		return err
	}
	if err := c.reg.ensureRepo(ctx, c.run, repo); err != nil {
		return err
	}
	// oras resolves the file arg relative to CWD and records it verbatim as the title,
	// so run the push from `dir` to keep the title bare. push is sequential, so the
	// transient chdir is safe; restore CWD afterwards.
	prevWD, err := os.Getwd()
	if err != nil {
		return err
	}
	if err := os.Chdir(dir); err != nil {
		return err
	}
	_, pushErr := c.oras(ctx, "push", ref, base)
	if cderr := os.Chdir(prevWD); cderr != nil && pushErr == nil {
		pushErr = cderr
	}
	if pushErr != nil {
		return pushErr
	}
	if _, err := c.oras(ctx, "manifest", "fetch", ref); err != nil {
		return fmt.Errorf("push verify failed (manifest not fetchable): %w", err)
	}
	return nil
}

// paletteReq issues a Palette API request and returns the body + status code.
func (c *client) paletteReq(ctx context.Context, method, path string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.opts.paletteAPI+path, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("ApiKey", c.opts.paletteKey)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return b, resp.StatusCode, err
}

func (c *client) triggerSync(ctx context.Context) error {
	_, code, err := c.paletteReq(ctx, http.MethodPost, c.reg.syncPath(c.opts.regUID))
	if err != nil {
		return fmt.Errorf("sync trigger: %w", err)
	}
	if code != http.StatusOK && code != http.StatusAccepted {
		return fmt.Errorf("sync trigger: unexpected HTTP %d", code)
	}
	return nil
}

// packCatalog is the shape of GET /v1/packs/<name>/registries/<uid>.
type packCatalog struct {
	Layer string `json:"layer"`
	Tags  []struct {
		Tag     string `json:"tag"`
		PackUID string `json:"packUid"`
	} `json:"tags"`
	PackValues []struct {
		PackUID string `json:"packUid"`
		Values  string `json:"values"`
	} `json:"packValues"`
}

// findValid reports whether the catalog contains the version with non-empty
// values. done is true once the version tag is present (valid or empty-values).
func (pc packCatalog) findValid(version string) (ok, done bool) {
	for _, t := range pc.Tags {
		if t.Tag != version {
			continue
		}
		for _, v := range pc.PackValues {
			if v.PackUID == t.PackUID && strings.TrimSpace(v.Values) != "" {
				return true, true
			}
		}
		return false, true // present but values empty
	}
	return false, false
}

// validate polls the catalog until the pack version appears with non-empty values.
func (c *client) validate(ctx context.Context, p pack, deadline time.Time, out io.Writer) error {
	for time.Now().Before(deadline) {
		if layer, ok, done := c.pollCatalog(ctx, p); done {
			if !ok {
				return fmt.Errorf("%s present in catalog but values are EMPTY", p.ref())
			}
			fmt.Fprintf(out, "  VALID in Palette   %s  layer=%s values=present\n", p.ref(), layer)
			return nil
		}
		wait := pollInterval
		if d := time.Until(deadline); d < wait {
			wait = d
		}
		if wait <= 0 {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
	return fmt.Errorf("%s did not appear in the Palette catalog before timeout", p.ref())
}

// pollCatalog fetches the pack's catalog entry once, returning its layer plus
// whether the version is present (done) and has non-empty values (ok). A
// transient error or unparseable body is treated as not-yet-present.
func (c *client) pollCatalog(ctx context.Context, p pack) (layer string, ok, done bool) {
	b, code, err := c.paletteReq(ctx, http.MethodGet, "/v1/packs/"+p.Name+"/registries/"+c.opts.regUID)
	if err != nil || code != http.StatusOK {
		return "", false, false
	}
	var pc packCatalog
	if json.Unmarshal(b, &pc) != nil {
		return "", false, false
	}
	ok, done = pc.findValid(p.Version)
	return pc.Layer, ok, done
}

// resolveTarget applies name/version overrides and auto-revision, staging a
// repackaged copy (with a rewritten pack.json) when the name or version changes.
// The returned cleanup removes any temp staging dir (a no-op when unchanged).
func (c *client) resolveTarget(ctx context.Context, src pack) (pack, func(), error) {
	name := src.Name
	if c.opts.nameOverride != "" {
		name = c.opts.nameOverride
	}
	version := src.Version
	if c.opts.versionOverride != "" {
		version = c.opts.versionOverride
	}
	if c.opts.autoRevision {
		base, _ := splitRev(version)
		next, err := c.nextRevision(ctx, name, base)
		if err != nil {
			return pack{}, func() {}, err
		}
		version = next
	}
	if name == src.Name && version == src.Version {
		return src, func() {}, nil
	}
	dir, cleanup, err := stagePack(src, name, version)
	if err != nil {
		return pack{}, func() {}, err
	}
	return pack{Name: name, Version: version, Layer: src.Layer, dir: dir}, cleanup, nil
}

// splitRev splits "2.6.5-4" into ("2.6.5", 4). A version with no trailing numeric
// suffix has revision 0, e.g. "2.6.5" -> ("2.6.5", 0).
func splitRev(v string) (base string, rev int) {
	i := strings.LastIndex(v, "-")
	if i < 0 {
		return v, 0
	}
	n, err := strconv.Atoi(v[i+1:])
	if err != nil {
		return v, 0
	}
	return v[:i], n
}

// nextRevision returns the next unused version for base: the bare base if nothing
// exists yet, else base-<maxRev+1> (the bare base counts as revision 0).
func (c *client) nextRevision(ctx context.Context, name, base string) (string, error) {
	tags, err := c.repoTags(ctx, name)
	if err != nil {
		return "", err
	}
	maxRev := -1
	for _, t := range tags {
		if b, r := splitRev(t); b == base && r > maxRev {
			maxRev = r
		}
	}
	if maxRev < 0 {
		return base, nil
	}
	return fmt.Sprintf("%s-%d", base, maxRev+1), nil
}

// repoTags lists the registry tags for a pack repo (empty when it doesn't exist).
func (c *client) repoTags(ctx context.Context, name string) ([]string, error) {
	ref := fmt.Sprintf("%s/%s/%s", c.opts.registry, c.opts.basePath, name)
	out, err := c.oras(ctx, "repo", "tags", ref)
	if err != nil {
		msg := err.Error()
		if strings.Contains(msg, "not found") || strings.Contains(msg, "NAME_UNKNOWN") ||
			strings.Contains(msg, "access to the resource is denied") {
			return nil, nil // repo not created yet
		}
		return nil, err
	}
	var tags []string
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			tags = append(tags, line)
		}
	}
	return tags, nil
}

// stagePack copies src into a temp dir named <name>-<version> with pack.json's
// name+version rewritten, so a renamed/re-versioned pack stays self-consistent.
func stagePack(src pack, name, version string) (string, func(), error) {
	tmp, err := os.MkdirTemp("", "packsync-*")
	if err != nil {
		return "", func() {}, err
	}
	cleanup := func() { os.RemoveAll(tmp) }
	staged := filepath.Join(tmp, name+"-"+version)
	if err := copyTree(src.dir, staged); err != nil {
		cleanup()
		return "", func() {}, err
	}
	if err := rewritePackJSON(filepath.Join(staged, "pack.json"), name, version); err != nil {
		cleanup()
		return "", func() {}, err
	}
	return staged, cleanup, nil
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o644)
	})
}

// rewritePackJSON sets name+version in pack.json, preserving other fields.
func rewritePackJSON(path, name, version string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	m["name"] = name
	m["version"] = version
	out, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(out, '\n'), 0o644)
}
