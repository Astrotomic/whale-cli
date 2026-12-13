# Whale

**An APT-inspired package manager for Docker Compose projects.**

Whale discovers Compose projects, reads container update information from [Cup](https://github.com/sergi0g/cup), checks pinned Dockerfile image references against registry tags, and performs deliberately controlled upgrades. It is a standalone Go CLI: no daemon, database, Docker socket proxy, or orchestration platform.

> **v0.2.0 is an early, conservative implementation.** It reads Cup's detailed JSON (`/api/v3/json`) and uses its verified `new_tag` when present. Never assume a green container health check guarantees an application or database is compatible with a new image.

## Install

Download the binary for your OS/architecture from the [latest release](https://github.com/Astrotomic/whale-cli/releases/latest), extract it, and put `whale` on your `PATH`. Or build with Go 1.23+: `go build -o whale .`.

Run Whale as the **same Unix user as your Docker Compose projects**, with access to the appropriate Docker daemon (including rootless Docker). Never run it with `sudo docker` solely to bypass socket permissions.

## Configuration

Optional `~/.config/whale/config.json`:

```json
{
  "projects_dir": "/home/containers/projects",
  "cup_url": "",
  "local_images": ["bambus-auth"],
  "state_dir": "/home/containers/.local/state/whale"
}
```

Defaults are `~/projects`, native `cup check --raw`, and `~/.local/state/whale`. Environment overrides: `WHALE_CONFIG`, `WHALE_PROJECTS_DIR`, `WHALE_CUP_URL`, `WHALE_STATE_DIR`. Only immediate subdirectories containing `compose.yml` are discovered. Compose JSON output is used to identify services and images.

The Cup URL must be a **trusted localhost or private endpoint**, not an arbitrary untrusted HTTP service. By default Whale executes Cup locally, resolving the Docker socket. With an explicit Cup URL it reads the latest HTTP snapshot instead. The `/api/v3/json` API reports the `result.info.new_tag` for supported version updates; digest-only updates can refresh versioned or mutable tags. Whale never guesses a target tag if Cup does not supply one. Dockerfile checks are separate, read-only registry tag lookups; they do not pull images.

## Commands

```sh
whale update                  # refresh Cup and Dockerfile image reference checks
whale list                    # installed projects, images, Cup update status
whale list --upgradable
whale list --verbose
whale hold kept               # exclude this project from upgrades
whale unhold kept
whale upgrade kept --dry-run   # preview eligible image changes
whale upgrade emby-mcp --dry-run # preview Dockerfile dependency changes
whale upgrade emby-mcp         # confirm Dockerfile rewrite, build and redeploy
whale upgrade kept --to ghcr.io/example/kept:1.9.7
whale upgrade kept --to ghcr.io/example/kept:1.9.7 --yes
whale upgrade -y              # eligible projects
whale autoremove --dry-run
whale autoremove              # remove eligible unused images, with confirmation
```

For immutable tags, Whale uses Cup's `new_tag` when available. Otherwise, supply a **complete and independently verified** replacement with `--to`. `--to` requires a single-service project, an update indicated by Cup, and the same image repository. Major upgrades are excluded from bulk upgrades and require selecting a project explicitly. Projects with multiple services requiring updates are not automatically upgraded. For digest updates and recognized mutable tags Whale can pull the same tag and recreate the affected service without modifying Compose.

For normal image upgrades, Whale saves a Compose backup before making changes and runs `docker compose config -q`, `docker compose pull SERVICE`, and `docker compose up -d --wait --no-deps SERVICE`. `--wait` requires working Docker Compose health checks for meaningful readiness evaluation; services without health checks may only be considered running. The CLI currently **does not** verify your reverse proxy health endpoint or test application functionality.

### Dockerfile build image updates (v0.2.0)

Services with `build:` are discovered from `docker compose config --format json`, including services without an explicit `image:`. Whale reads their local Dockerfile within the Compose project, follows pinned literal `FROM` references and external `COPY --from=IMAGE` references, and excludes `scratch`, stage aliases and numeric stages. Direct Docker Hub and OCI registry tag listing (including public GHCR) finds newer numeric versions while retaining the existing tag prefix (`v`) and variant (`-slim`, etc.). No Digest update detection is performed for Dockerfile references. Registry failures are reported as `error` rather than silently suggesting an update; private registries may not support anonymous listing.

`whale list` includes additional rows named `SERVICE [FROM]` and `SERVICE [COPY]`; `whale list --upgradable` also includes these build dependency rows. `whale upgrade PROJECT --dry-run` previews them. A confirmed single-service build upgrade saves the original Compose file, Dockerfile and prior container image ID under the rollback directory, rewrites only the selected literal Dockerfile image tokens, executes `docker compose config -q`, `docker compose build --pull SERVICE`, then `docker compose up -d --wait --no-deps SERVICE`. The old built image ID remains protected by `autoremove` via its rollback backup. Build and redeploy are **not** performed by `whale update`.

Bulk upgrades skip Dockerfile dependency major-version jumps. Select the affected project explicitly for a major upgrade, after reading its compatibility notes. `--to IMAGE` is only for Compose images, not Dockerfile dependencies. Dockerfile rewrites are conservative: interpolated ARG/ENV image references, digest-pinned images, remote build contexts, inline Dockerfiles, multi-line instructions and image variants without numeric tags are not upgraded automatically. If a build fails, Whale restores the Dockerfile (not application data); if redeployment fails after a successful build, Whale leaves backups for manual recovery and does **not** automatically roll back volumes, data or application state. Do not treat image version freshness as proof of application compatibility.

PyPI, npm, Go module dependencies and package manager files are out of scope. For example, `pip install zimi-mcp==1.15.3` is not checked by this feature.

`hold` and `unhold` act on **whole projects**, not individual services. `autoremove` protects image IDs referenced by discovered Compose projects, all containers (including stopped ones), and recorded rollback backups. Legacy backups without image IDs block cleanup. It never uses force or removes volumes. Images used by undiscovered projects are not protected unless a container exists. Docker may refuse removal of multiply tagged images. Rollback commands and safe database migrations remain future work.

### Safety limitations

- Compose file editing supports only one plain literal `image:` declaration under the chosen service. Interpolated images, YAML anchors, generated files, and advanced layouts are deliberately unsupported.
- New backups record the prior running container image ID (or the tagged image ID if no container can be found). Backups are retained under `~/.local/state/whale/rollback/`; they are **configuration backups only**, not image, volume or database backups.
- An error after an image pull, build or container recreation leaves the saved Compose/Dockerfile backup for **manual recovery**. No automatic data rollback or downgrade is attempted.
- Cup's latest snapshot can be stale; always verify releases and migration notes before upgrading. Check release notes, database compatibility and a reliable external backup before upgrading stateful applications.
- Project scanning assumes a trusted project directory and trusted Compose files. Executing `docker compose config` may resolve environment values; Whale does not display its raw JSON.

## Development and releases

`go test ./...`, `go vet ./...`, `go build ./...`.

CI validates pull requests and non-main branches. A push to `main` builds Linux, macOS and Windows binaries and publishes a GitHub release tagged with the `version` file, mirroring the build/release separation of [Astrotomic/emby-plugin-wikidata](https://github.com/Astrotomic/emby-plugin-wikidata). Releases are not overwritten; bump `version` to publish a new one.

MIT licensed.
