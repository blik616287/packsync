package main

import (
	"context"
	"fmt"
	"strings"
)

// registry abstracts an OCI registry backend (ECR, Harbor/basic-auth OCI, ...):
// how oras authenticates to it, whether a repo must be pre-created, and which
// Palette registry-sync endpoint applies.
type registry interface {
	// credentials returns the oras-login username/password for the registry.
	credentials(ctx context.Context, run runFunc) (user, pass string, err error)
	// ensureRepo makes sure the repo exists before an oras push (may be a no-op).
	ensureRepo(ctx context.Context, run runFunc, repo string) error
	// syncPath is the Palette registry-sync endpoint for regUID.
	syncPath(regUID string) string
	// desc is a short human description of the backend + auth in use.
	desc() string
}

const (
	registryECR    = "ecr"
	registryHarbor = "harbor"
	registryZot    = "zot"
	registryBasic  = "basic"
	registryOCI    = "oci"
)

// registryTypes lists the accepted -registry-type values. Harbor and zot are both
// basic-auth OCI registries (username/password + Palette's /basic/sync endpoint).
var registryTypes = []string{registryECR, registryHarbor, registryZot, registryBasic}

func validRegistryType(t string) bool {
	switch t {
	case "", registryECR, registryHarbor, registryZot, registryBasic, registryOCI:
		return true
	default:
		return false
	}
}

// isBasicType reports whether t is a basic-auth OCI backend.
func isBasicType(t string) bool {
	switch t {
	case registryHarbor, registryZot, registryBasic, registryOCI:
		return true
	default:
		return false
	}
}

// newRegistry builds the backend for opts.registryType (empty defaults to ECR).
func newRegistry(opts options) registry {
	switch {
	case isBasicType(opts.registryType):
		kind := opts.registryType
		if kind == "" || kind == registryOCI {
			kind = registryBasic
		}
		return &basicRegistry{kind: kind, username: opts.username, password: opts.password}
	default: // ecr / empty
		e := &ecrRegistry{opts: opts, awsArgs: []string{"--region", opts.region}}
		if opts.profile != "" {
			e.awsArgs = append(e.awsArgs, "--profile", opts.profile)
		} else {
			e.awsEnv = []string{
				"AWS_ACCESS_KEY_ID=" + opts.accessKeyID,
				"AWS_SECRET_ACCESS_KEY=" + opts.secretAccessKey,
			}
			if opts.sessionToken != "" {
				e.awsEnv = append(e.awsEnv, "AWS_SESSION_TOKEN="+opts.sessionToken)
			}
		}
		return e
	}
}

// ---- ECR (AWS) ----

type ecrRegistry struct {
	opts    options
	awsArgs []string // e.g. [--region, us-east-2, --profile, coaa]
	awsEnv  []string // AWS_ACCESS_KEY_ID=... etc. (empty in profile mode)
}

func (e *ecrRegistry) aws(ctx context.Context, run runFunc, args ...string) (string, error) {
	full := append(append([]string(nil), e.awsArgs...), args...)
	return run(ctx, "", e.awsEnv, "aws", full...)
}

func (e *ecrRegistry) credentials(ctx context.Context, run runFunc) (string, string, error) {
	pw, err := e.aws(ctx, run, "ecr", "get-login-password")
	if err != nil {
		return "", "", err
	}
	return "AWS", strings.TrimSpace(pw), nil
}

func (e *ecrRegistry) ensureRepo(ctx context.Context, run runFunc, repo string) error {
	if _, err := e.aws(ctx, run, "ecr", "describe-repositories", "--repository-names", repo); err == nil {
		return nil
	}
	if _, err := e.aws(ctx, run, "ecr", "create-repository", "--repository-name", repo); err != nil {
		return fmt.Errorf("create repo %s: %w", repo, err)
	}
	return nil
}

func (e *ecrRegistry) syncPath(regUID string) string {
	return "/v1/registries/oci/" + regUID + "/ecr/sync"
}

func (e *ecrRegistry) desc() string {
	if e.opts.profile != "" {
		return "ecr profile " + e.opts.profile
	}
	return "ecr access-key " + redact(e.opts.accessKeyID)
}

// ---- Harbor / zot / basic-auth OCI ----

type basicRegistry struct {
	kind               string // harbor | zot | basic (for description only)
	username, password string
}

func (b *basicRegistry) credentials(_ context.Context, _ runFunc) (string, string, error) {
	return b.username, b.password, nil
}

// Harbor/zot auto-create the repo on first push (within an existing project/repo
// namespace), so there is nothing to pre-create.
func (b *basicRegistry) ensureRepo(_ context.Context, _ runFunc, _ string) error { return nil }

func (b *basicRegistry) syncPath(regUID string) string {
	return "/v1/registries/oci/" + regUID + "/basic/sync"
}

func (b *basicRegistry) desc() string { return b.kind + " user " + b.username }
