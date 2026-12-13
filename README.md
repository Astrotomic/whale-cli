# Whale

**An APT-inspired package manager for Docker Compose projects.**

Whale discovers Compose projects, reads container update information from [Cup](https://github.com/sergi0g/cup), and performs deliberately controlled upgrades. It is a standalone Go CLI: no daemon, database, Docker socket proxy, or orchestration platform.

> **v0.1.3 is an early, conservative implementation.** It reads Cup's detailed JSON (`/api/v3/json`) and uses its verified `new_tag` when present. Never assume a green container health check guarantees an application or database is compatible with a new image.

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

The Cup URL must be a **trusted localhost or private endpoint**, not an arbitrary untrusted HTTP service. By default Whale executes Cup locally, resolving the Docker socket. With an explicit Cup URL it reads the latest HTTP snapshot instead. The `/api/v3/json` API reports the `result.info.new_tag` for supported version updates; digest-only updates can refresh versioned or mutable tags. Whale never guesses a target tag if Cup does not supply one.

## Commands

```sh
whale update                  # refresh the Cup snapshot
whale list                    # installed projects, images, Cup update status
whale list --upgradable
whale list --verbose
whale hold kept               # exclude this project from upgrades
whale unhold kept
whale upgrade kept --dry-run   # preview eligible image changes
whale upgrade kept --to ghcr.io/example/kept:1.9.7
whale upgrade kept --to ghcr.io/example/kept:1.9.7 --yes
whale upgrade -y              # eligible projects
whale autoremove --dry-run
whale autoremove              # remove eligible unused images, with confirmation
```

For immutable tags, Whale uses Cup's `new_tag` when available. Otherwise, supply a **complete and independently verified** replacement with `--to`. `--to` requires a single-service project, an update indicated by Cup, and the same image repository. Major upgrades are excluded from bulk upgrades and require selecting a project explicitly. Projects with multiple services requiring updates are not automatically upgraded in v0.1. For digest updates and recognized mutable tags Whale can pull the same tag and recreate the affected service without modifying Compose.

Whale saves a Compose backup before making changes and runs `docker compose config -q`, `docker compose pull SERVICE`, and `docker compose up -d --wait --no-deps SERVICE`. `--wait` requires working Docker Compose health checks for meaningful readiness evaluation; services without health checks may only be considered running. The CLI currently **does not** verify your reverse proxy health endpoint or test application functionality.

`hold` and `unhold` act on **whole projects**, not individual services. `autoremove` protects image IDs referenced by discovered Compose projects, all containers (including stopped ones), and recorded rollback backups. Legacy backups without image IDs block cleanup. It never uses force or removes volumes. Images used by undiscovered projects are not protected unless a container exists. Docker may refuse removal of multiply tagged images. Rollback commands and safe database migrations remain future work.

### Safety limitations

- Compose file editing supports only one plain literal `image:` declaration under the chosen service. Interpolated images, YAML anchors, generated files, and advanced layouts are deliberately unsupported.
- New backups record the previous image ID. Backups are retained under `~/.local/state/whale/rollback/`; they are **configuration backups only**, not image, volume or database backups.
- An error after an image pull or container recreation leaves the saved Compose backup for **manual recovery**. No automatic data rollback or downgrade is attempted.
- Cup's latest snapshot can be stale; always verify releases and migration notes before upgrading. Check release notes, database compatibility and a reliable external backup before upgrading stateful applications.
- Project scanning assumes a trusted project directory and trusted Compose files. Executing `docker compose config` may resolve environment values; Whale does not display its raw JSON.

## Development and releases

`go test ./...`, `go vet ./...`, `go build ./...`.

CI validates pull requests and non-main branches. A push to `main` builds Linux, macOS and Windows binaries and publishes a GitHub release tagged with the `version` file, mirroring the build/release separation of [Astrotomic/emby-plugin-wikidata](https://github.com/Astrotomic/emby-plugin-wikidata). Releases are not overwritten; bump `version` to publish a new one.

MIT licensed.


`whale autoremove --dry-run` displays repository tags, image sizes, short IDs and total image size (not guaranteed reclaimed space). Candidates are sorted by size and protection rules are unchanged.
