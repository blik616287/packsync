# packsync

Push Helm-based **Spectro Cloud Palette** packs to an OCI registry, trigger the
Palette registry sync, and validate that each pack landed in the catalog — one
command, with a non-zero exit if anything fails.

For each pack directory it:

1. **logs in** to the registry (ECR via `aws ecr get-login-password`; Harbor/zot
   via username/password),
2. **pushes** — tars the pack, ensures the repo, `oras push`, then `oras manifest
   fetch` to confirm the artifact landed,
3. **syncs** the Palette registry once (`/ecr/sync` or `/basic/sync`),
4. **validates** — polls the Palette catalog until each pack version appears with
   non-empty values.

## Quickstart

```sh
# 1. build it (or: go install github.com/blik616287/packsync@latest)
make build

# 2. dry run — push + verify to the registry, skip the Palette sync while iterating
PALETTE_KEY=… ./packsync -skip-sync \
  -registry 376129860391.dkr.ecr.us-east-2.amazonaws.com -profile coaa \
  ./packs/vast-csi-2.6.5-4

# 3. full round trip — push, sync the Palette registry, validate the catalog
PALETTE_KEY=… ./packsync \
  -registry 376129860391.dkr.ecr.us-east-2.amazonaws.com -profile coaa \
  -reg-uid <palette-registry-uid> \
  ./packs/vast-csi-2.6.5-4 ./packs/vast-cosi-2.6.5-4
```

### Guidelines for use

- **Pass secrets via env, not flags.** `PALETTE_KEY`, `REGISTRY_PASSWORD`, and the
  `AWS_*` vars keep credentials out of shell history and the process table.
- **Iterate with `-skip-sync`.** Push + manifest-verify only, so you confirm the
  artifact lands before spending the minutes a Palette sync + catalog poll take.
- **Name pack dirs exactly `<name>-<version>`.** packsync refuses to guess — the dir
  basename must equal `pack.json`'s `name`+`version` (Palette's scanner keys off it).
- **Bump revisions with `-auto-revision`** instead of hand-editing versions: it reads
  the registry's existing tags and pushes the next `<base>-<N+1>`, repackaging
  `pack.json` to stay self-consistent.
- **Batch related packs in one invocation.** One login + one sync covers them all, and
  the exit code is non-zero if *any* pack fails — so it drops straight into CI.
- **Match `-base-path` to your Palette registry's scan path.** It defaults to the ISC
  `spectro-packs/spectro-packs/archive`; a differently-configured registry needs its own.
- **Pick the backend with `-registry-type`** — `ecr` (AWS auth) or `harbor`/`zot`
  (username/password); the correct Palette sync endpoint is selected automatically.

## Requirements

- [`oras`](https://oras.land) on `PATH` (all registries).
- `aws` CLI on `PATH` (only for `-registry-type ecr`).
- Pack dirs named exactly `<name>-<version>` (matching `pack.json`); Palette keys
  off that name.

## Install

```sh
go install github.com/blik616287/packsync@latest   # or: make install
make build                                          # static binary ./packsync
```

## Usage

### ECR (AWS)

```sh
# with an AWS profile
PALETTE_KEY=<key> packsync \
  -registry 376129860391.dkr.ecr.us-east-2.amazonaws.com \
  -profile coaa \
  -reg-uid 68f2bc923857a4e6c13476b0 \
  packs/vast-csi-2.6.5-4 packs/vast-cosi-2.6.5-4 packs/vast-block-2.6.5-4

# or with explicit AWS creds instead of a profile (mutually exclusive)
packsync -registry <ecr> -access-key-id AKIA... -secret-access-key ... [-session-token ...] ...
```

The region is parsed from the ECR endpoint; override with `-region`.

### Harbor / zot (basic-auth OCI)

```sh
PALETTE_KEY=<key> REGISTRY_PASSWORD=<pw> packsync \
  -registry-type harbor \
  -registry harbor.example.com \
  -username 'robot$packsync' \
  -reg-uid <palette-registry-uid> \
  packs/vast-csi-2.6.5-4
```

`-registry-type zot` behaves the same (both use Palette's `/basic/sync`).

### Versioning

- Default: use the version from `pack.json`.
- `-pack-version 2.6.5-7` — override the version (repackages `pack.json` to match).
- `-pack-name <name>` — override the pack name.
- `-auto-revision` — push the next unused revision: queries the registry's existing
  tags for `<base>` and pushes `<base>-<N+1>` (the bare base counts as revision 0;
  nothing yet → the bare base).

`-pack-name`/`-pack-version` require a single pack dir; `-pack-version` and
`-auto-revision` are mutually exclusive.

### Credentials

Secrets can come from the environment to keep them out of `argv`:

| purpose            | flag                  | env                     |
|--------------------|-----------------------|-------------------------|
| Palette API key    | `-palette-key`        | `PALETTE_KEY`           |
| Palette API URL    | `-palette-api`        | `PALETTE_API`           |
| Harbor/zot user    | `-username`           | `REGISTRY_USERNAME`     |
| Harbor/zot pass    | `-password`           | `REGISTRY_PASSWORD`     |
| AWS profile        | `-profile`            | `AWS_PROFILE`           |
| AWS access key     | `-access-key-id`      | `AWS_ACCESS_KEY_ID`     |
| AWS secret         | `-secret-access-key`  | `AWS_SECRET_ACCESS_KEY` |
| AWS session token  | `-session-token`      | `AWS_SESSION_TOKEN`     |

`-skip-sync` pushes + verifies only. Run `packsync -help` for all flags.
The Palette scan path defaults to `spectro-packs/spectro-packs/archive` and is
tunable with `-base-path` (repo = `<base-path>/<packName>`).

## Build & release

The Makefile drives everything; Docker builds are reproducible (the Go toolchain
version is pinned in the `Dockerfile`).

```sh
make build          # static host binary
make test           # go test -race -cover
make lint           # gofmt + vet + staticcheck + golangci-lint (design tier)
make metrics        # cyclomatic + cognitive complexity report (gocyclo, gocognit)
make docker-build   # static linux/amd64 binary in Docker -> ./dist/packsync
make dist           # cross-compiled static binaries for all platforms -> ./dist
make docker-image   # runnable image bundling aws + oras
make help           # list targets
```

Static analysis runs in CI (`.github/workflows/ci.yml`) and locally via `make lint`.
Beyond the usual bug/style linters, `.golangci.yml` enables a **design tier**
(`cyclop`, `gocognit`, `funlen`, `nestif`, `dupl`, `gocritic`, `maintidx`, …) that
guards against complexity and duplication creep.

## License

MIT — Copyright (c) 2026 Martin Forde <mforde84@gmail.com> (bliklabs.com). See [LICENSE](LICENSE).
