# corral

**Self-hosted GitHub Actions runners on one Docker host, run by a single container.**

[![Build and Push Images](https://github.com/oeasenet/corral/actions/workflows/docker-build-push.yml/badge.svg)](https://github.com/oeasenet/corral/actions/workflows/docker-build-push.yml)
[![License: Apache-2.0](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

corral is a small controller that talks to the Docker daemon on the machine it runs on, keeps the
runner containers you asked for registered with GitHub, replaces broken or outdated ones without
interrupting jobs, keeps their images on the latest `actions/runner` release by itself, and gives you a
web dashboard (light and dark, following your system unless you pick one) and a JSON API to change all
of that at runtime.

```mermaid
graph LR
    subgraph host["Docker host"]
        C["corral<br/>GITHUB_PAT · settings · web UI"]
        R1["runner (ubuntu)"]
        R2["runner (ubuntu)"]
        R3["runner (debian)"]
    end
    C -- "Docker socket: create / stop / remove" --> R1
    C -- " " --> R2
    C -- " " --> R3
    C -- "registration tokens, runner list, delete" --> GH["GitHub API"]
    R1 -- "jobs" --> GH
```

**When to use it.** You have one machine (or a few, each with its own corral) and want GitHub Actions
runners on it without hand-written compose files, cron jobs for updates or Kubernetes. If you run
Kubernetes, [actions-runner-controller](https://github.com/actions/actions-runner-controller) is the
better fit.

## Quick start

Two images, published to GHCR and Docker Hub — use whichever registry you prefer:

|            | GHCR                                       | Docker Hub                       |
|------------|--------------------------------------------|----------------------------------|
| controller | `ghcr.io/oeasenet/corral`                  | `oease/corral`                   |
| runners    | `ghcr.io/oeasenet/corral/runner:<flavor>`  | `oease/corral-runner:<flavor>`   |

On a host with Docker Engine and Compose v2, put these two files in a directory:

`compose.yaml`

```yaml
services:
  corral:
    image: ghcr.io/oeasenet/corral:latest    # or: oease/corral:latest
    restart: unless-stopped
    environment:
      GITHUB_OWNER: ${GITHUB_OWNER}          # organization; for a single repository use RUNNER_REGISTER_TO=owner/repo
      GITHUB_PAT: ${GITHUB_PAT}              # token that can manage self-hosted runners (see below)
      # ADMIN_PASSWORD: ${ADMIN_PASSWORD}    # optional dashboard login (user: admin)
      # RUNNER_COUNT: "2"                    # first pool's size; everything else is changed in the dashboard
      # RUNNER_IMAGE: oease/corral-runner:ubuntu   # pull runner images from Docker Hub instead of GHCR
      # RUNNER_CACHE_VOLUME: corral-cache    # share Go/npm/pip caches between the first pool's runners
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
      - corral-data:/data
    ports:
      - "8080:8080"                          # dashboard; "127.0.0.1:8080:8080" keeps it local to the host

volumes:
  corral-data:
```

`.env`

```
GITHUB_OWNER=your-org
GITHUB_PAT=ghp_your_token
```

Then:

```bash
docker compose up -d
open http://<host>:8080       # the dashboard
```

Prefer the repository's fuller `docker-compose.yml` (every option as an `.env` variable, `make` helpers)?
`git clone https://github.com/oeasenet/corral.git && cd corral && cp .env.example .env && docker compose up -d`.

`GITHUB_PAT` must be allowed to manage self-hosted runners for `GITHUB_OWNER`: a classic token with
`admin:org` (organization runners) or `repo` (repository runners), or a fine-grained token with the
organization permission **Self-hosted runners: Read and write**. It never leaves the controller; runners
only receive a one-hour registration token when they are created.

Within a minute the runners appear under **Settings → Actions → Runners** of your organization (or
repository, with `RUNNER_REGISTER_TO=owner/repo`), labelled `self-hosted`, `Linux`, `X64`/`ARM64`, their
OS (`ubuntu`, `ubuntu-26.04`, …) and whatever you configure. Use them like this:

```yaml
jobs:
  build:
    runs-on: [self-hosted, ubuntu]
```

The dashboard has no login by default (it is meant to sit behind your firewall). Set `ADMIN_PASSWORD` in
`.env` to require one (user `admin`), and `BIND_ADDR=127.0.0.1` to keep it local to the host.

## Features

- **Pools.** A pool is one runtime environment with its own runner count, labels, runner group and
  options. Run Ubuntu and Debian side by side; scale each with **+ / −**; add or delete pools in the UI.
- **Flavors.** Runner images for `ubuntu` (26.04), `debian` (13) and `minideb` (Bitnami's Debian 13),
  each with the current [actions/runner](https://github.com/actions/runner), the Docker CLI (buildx +
  compose), the GitHub CLI and common build tooling — or any custom image. Adding a flavor is one
  directory ([below](#adding-a-flavor)).
- **Automatic OS labels.** Every runner labels itself with its flavor and OS (`debian, debian-13`), so
  workflows pick an environment with `runs-on: [self-hosted, debian]`.
- **Automatic updates.** CI publishes new images within hours of an `actions/runner` release (and
  rebuilds weekly for OS patches); the controller pulls each pool's image every hour and replaces idle
  runners built from an older image, one at a time. Persistent runners also self-update in place.
- **Never mid-job.** Scaling down, settings changes, image updates and recreation all *drain*: the runner
  finishes its current job, then stops; its replacement is created while it drains.
- **Ephemeral mode** per pool: a fresh container for every job, replaced afterwards.
- **Shared caches.** A pool can mount one Docker volume (or host directory) at `/cache` in all of its
  runners, with Go, golangci-lint, npm and pip pointed at it: a module is downloaded once per host, not
  once per runner and again after every image update ([below](#shared-cache)).
- **Docker in jobs.** The host's Docker socket is mounted into runners by default, so jobs can build and
  run images; a *host work directory base* makes `docker run -v $PWD:…` inside jobs work too. Or give a
  pool a Docker daemon of its own, so its images, build cache and containers stay apart from the host's
  and other pools' ([below](#docker-in-jobs)).
- **One binary, no dependencies.** Go standard library only, a small Alpine image, `linux/amd64` and
  `linux/arm64`. Settings live in one JSON file; the JSON API does everything the UI does.

## Day-to-day

| Want to…                      | Do                                                                                       |
|-------------------------------|------------------------------------------------------------------------------------------|
| add / remove runners          | **+ / −** on the pool; extras are drained idle-first                                     |
| run another OS                | **Add pool**, pick the runtime; each pool has its own count, labels and options          |
| kill one specific runner      | **Destroy** on its row (waits for its job, removes it, lowers its pool's count by one)   |
| get a fresh one               | **Recreate** (same, but keeps the count)                                                 |
| change labels, group, image…  | open *Pool settings*, save: runners roll one at a time, idle ones first                  |
| keep a pool off the host's Docker | *Pool settings* → Docker: the pool's own daemon, or none                             |
| update to a new runner image  | happens by itself; **Pull & roll** / **Pull all** do it right now                        |
| see what happened             | *Events* (also on `docker compose logs`)                                                 |
| stop everything               | scale pools to 0 (drains all), then `make down`; the controller can restart any time — runners keep working without it |

Settings live in the `corral-data` volume (`/data/settings.json`); the `RUNNER_*` variables in `.env`
only seed the first pool on the first start.

**How the loop works.** Every 30 s (and after every UI action) the controller compares desired and actual
state per pool: exited or unhealthy containers are removed and replaced, missing runners are created with
fresh registration tokens, extra ones are drained (idle and oldest first), outdated ones (settings or
image changed) are rolled one per pool per pass, runners of deleted pools retire, and offline GitHub
registrations that lost their container are deleted. Every hour it also pulls the pools' images and looks
up the latest `actions/runner` release, which the header shows next to what your images run.

## Configuration

### Controller (`corral` service environment)

| Variable | Description | Default |
|---|---|---|
| `GITHUB_PAT` | PAT that can manage the runners. **Required.** | – |
| `GITHUB_OWNER` / `RUNNER_REGISTER_TO` | Organization, or `owner/repo` for repository runners. **One is required.** | – |
| `ADMIN_PASSWORD` | Optional dashboard/API password (user `admin`); unset = no authentication. | – |
| `RUNNER_RUNTIME` | Runtime of the first pool: a flavor name or `custom` (first start only). | `ubuntu` |
| `RUNNER_COUNT`, `RUNNER_LABELS`, `RUNNER_GROUP`, `RUNNER_IMAGE`, `RUNNER_EPHEMERAL`, `RUNNER_DOCKER`, `RUNNER_WORK_BASE`, `RUNNER_CACHE_VOLUME`, `RUNNER_EXTRA_ENV`, `RUNNER_GRACEFUL_STOP_TIMEOUT` | The first pool's initial settings (first start only); `RUNNER_IMAGE` is an optional image override; `RUNNER_DOCKER` is `host`, `pool` or `none` (the older `RUNNER_DOCKER_SOCKET=true/false` still works). | `2`, –, –, –, `false`, `host`, –, –, –, `900` |
| `AUTO_UPDATE` | Pull pool images periodically and roll runners built from older ones. | `true` |
| `UPDATE_CHECK_INTERVAL` | How often; `0` disables the automatic check. | `1h` |
| `RUNNER_NAME_PREFIX` | Runner names are `<prefix>-<pool>-<6 hex>`. Give each host its own prefix when several corrals register to the same organization or repository: a controller deletes offline registrations with its prefix that have no container on its host. | `corral` |
| `REGISTRY_USERNAME` / `REGISTRY_PASSWORD` | Credentials for pulling runner images from a private registry. | – |
| `DOCKER_HOST` | Daemon address (`unix://…` or `tcp://…`). | `unix:///var/run/docker.sock` |
| `DOCKER_API_VERSION` | Engine API version to use instead of negotiating one (the daemon's newest, up to the newest corral is tested with). | negotiated |
| `RUNNER_DOCKER_SOCKET_PATH` | Host socket path mounted into runners. | `/var/run/docker.sock` |
| `POOL_DOCKER_IMAGE` | Image of the Docker daemons of pools with `docker: pool`. | `docker:dind` |
| `POOL_DOCKER_RUNTIME` | OCI runtime for those daemons, e.g. `sysbox-runc`; empty runs them `--privileged` ([Docker in jobs](#docker-in-jobs)). | – |
| `RECONCILE_INTERVAL` | Loop period. | `30s` |
| `FLAVORS_DIR` | The flavor catalog (baked into the image; `../images` when running from source). | `/etc/corral/images` |
| `GITHUB_URL`, `GITHUB_API_URL` | GitHub Enterprise Server: `https://ghe.example.com`, `https://ghe.example.com/api/v3`. | github.com |
| `PORT`, `DATA_DIR` | Listen port, settings directory. | `8080`, `/data` |

### Pool settings

`runtime` (a flavor or `custom`), `image` (override; blank = `ghcr.io/oeasenet/corral/runner:<runtime>`,
pin e.g. `…:ubuntu-2.339.0`), `count`, `labels` (comma-separated, added to the automatic ones), `group`
(organization runner group), `ephemeral`, `docker` (`host`, `pool` or `none`, see
[Docker in jobs](#docker-in-jobs); the older boolean `docker_socket` is still accepted), `work_base`
(absolute host path; each runner gets `<work_base>/<name>` bound at the identical path; not with
`docker: pool`, which shares work directories with its daemon by itself), `cache_volume` (a Docker volume name or an
absolute host path mounted at `/cache`; see [Shared cache](#shared-cache)), `extra_env` (`KEY=value` per
line, e.g. `ADDITIONAL_PACKAGES=kubectl`; it can override the cache defaults),
`graceful_stop_seconds` (how long a stopping runner waits for its job). Changing anything but `count`
reshapes the pool's runners, which are then rolled one at a time.

### Shared cache

Every runner otherwise keeps its tool caches inside its own container: a pool of nine runners downloads
the same Go modules and npm packages nine times, loses them whenever it is rolled onto a newer image,
and workflows that make up for it with `actions/cache` move gigabytes through GitHub's cache service.

Set a pool's **Shared cache** (`cache_volume`) to a volume name such as `corral-cache` (created and
labelled `corral.cache=true` if missing; several pools may share one) or to a host directory. It is
mounted at `/cache` in every runner of the pool, and these variables point at it unless the pool's
`extra_env` sets them differently:

```
CORRAL_CACHE_DIR=/cache
GOCACHE=/cache/go-build              GOMODCACHE=/cache/go-mod
GOLANGCI_LINT_CACHE=/cache/golangci-lint
npm_config_cache=/cache/npm          PIP_CACHE_DIR=/cache/pip
```

These caches are safe for concurrent jobs. Add others through `extra_env` once you know they are (for
example `BUN_INSTALL_CACHE_DIR=/cache/bun`), and turn off the duplicate download/upload of the same
cache in workflows, e.g. `actions/setup-go` with `cache: false`. Job containers (`container:` in a
workflow) do not see `/cache`. To start over: `docker volume rm corral-cache` while no runner uses it.

For pools whose jobs build images through the mounted Docker socket, the image cache lives in the host's
daemon, so:

- build with the daemon's own builder (`docker buildx build` on the default `docker` driver) rather than
  `docker/setup-buildx-action`'s default per-job `docker-container` builder, which starts empty and is
  removed after the job: every build would pull its base images and download its dependencies again;
- give the daemon's build cache room in `/etc/docker/daemon.json`, sized to the disk, e.g.
  `"builder": {"gc": {"enabled": true, "defaultKeepStorage": "60GB"}}`;
- keep such pools persistent: ephemeral mode starts every job with a cold container.

### Docker in jobs

A pool's `docker` setting decides how its jobs reach Docker:

| `docker` | Jobs get | Shared with |
|---|---|---|
| `host` (default) | the host's daemon through its socket | the host, the controller and every other `host` pool |
| `pool` | a daemon of the pool's own, run by the controller | the pool's runners only |
| `none` | no Docker | – |

With `pool`, the controller runs one `docker:dind` container per pool (`<prefix>-<pool>-docker`) and
points the pool's runners at it with `DOCKER_HOST`. It serves its API only on a unix socket in a volume
shared with those runners; nothing listens on TCP. Its `/var/lib/docker` is the volume
`<prefix>-<pool>-docker`, so the pool's images and build cache, which the daemon's own BuildKit keeps
between jobs, survive runner and daemon recreation. Runners keep their work directories in the volume
`<prefix>-<pool>-work`, mounted at the same path in the daemon, so `docker run -v "$PWD":/src …` sees the
checkout. Daemon and runners share the network `<prefix>-<pool>`, on which the daemon is called `docker`:
a port a job publishes is reachable as `docker:<port>`. The dashboard shows the daemon's state on the
pool. It is updated with the hourly image check like the runner images, but replaced only while none of
the pool's runners is busy; switching the pool to another mode removes the daemon once its last runner
is gone and keeps the volumes (`docker volume rm <prefix>-<pool>-docker <prefix>-<pool>-work
<prefix>-<pool>-docker-run` deletes them). Job containers (`container:` in a workflow) run there too, but
JavaScript actions inside them need the runner's bundled Node.js, which the daemon cannot see.

How strong the boundary is depends on how the daemon runs:

- **Privileged `docker:dind`** (the default) keeps each pool's images, build cache and containers apart
  from the host's and other pools'. It is not a security boundary against hostile jobs: a job that can
  start privileged containers on that daemon can still reach the host.
- **The same daemon under [Sysbox](https://github.com/nestybox/sysbox)** (`POOL_DOCKER_RUNTIME=sysbox-runc`
  once Sysbox is installed on the host) runs unprivileged, which makes it a real boundary.
- **A virtual machine per trust level**, each with its own corral, is the strongest and the heaviest.

To split one host by trust:

- Pools that run third-party code on the runner (`npm ci`, `bun install` and `pip install` run package
  scripts) get `docker: none`, or `pool` under Sysbox, and ideally `ephemeral`.
- A separate pool with the host's daemon (or its own) serves only jobs that run your own code, such as
  release builds. GitHub runner groups can limit a pool to repositories on every plan, but to specific
  workflows only on GitHub Enterprise; on other plans any workflow of an allowed repository, a pull
  request's included, can target any pool by its labels.

### API

Open by default; with `ADMIN_PASSWORD` set, every endpoint except `/health` requires basic auth.

```
GET    /api/state                       pools with their runners (Docker + GitHub status), events, latest runner release
PUT    /api/settings                    {"auto_update": true|false}
PUT    /api/pools/{name}                create or update a pool (any of the pool settings above)
DELETE /api/pools/{name}                remove the pool; its runners retire as they go idle
POST   /api/pools/{name}/scale          {"delta": 1} or {"count": 5}
POST   /api/pools/{name}/pull           pull that pool's image, roll outdated runners
POST   /api/pull                        same for every pool
POST   /api/runners/{name}/destroy      drain + remove, pool count − 1
POST   /api/runners/{name}/recreate     drain + remove, replaced on the next pass
POST   /api/reconcile                   run a pass now
GET    /health
```

## Runner images

Runner images are published to both registries with identical tags — `ghcr.io/oeasenet/corral/runner`
and `oease/corral-runner` on Docker Hub: `<flavor>` is the latest build of a flavor,
`<flavor>-<runner version>` (e.g. `ubuntu-2.339.0`) pins the `actions/runner` release, and `latest` is
the default flavor (`ubuntu`). The controller pulls from GHCR unless a pool's image override (or
`RUNNER_IMAGE` for the first pool) names another image, e.g. `oease/corral-runner:debian`; GHCR is the
default because it does not rate-limit anonymous pulls.
All flavors ship the same tooling: git, git-lfs, the GitHub CLI (`gh`), curl, wget, jq, zip/unzip,
zstd (so `actions/cache` compresses with zstd), build-essential, clang, cmake, ninja, autotools,
pkg-config, Python 3 with pip, venv and pipx, common dev headers, sudo, and the Docker CLI with buildx
and compose. `tini` runs as PID 1 (it forwards stop signals and reaps the processes jobs leave
behind), `LANG` is `C.UTF-8` and apt is non-interactive. Images carry the labels `corral.flavor` and
`corral.runner-version`.

For a manual `docker run` without the controller, set `RUNNER_REGISTER_TO` and a `RUNNER_TOKEN` (from
`POST /orgs/{org}/actions/runners/registration-token`). Optional: `RUNNER_NAME`, `RUNNER_LABELS`,
`RUNNER_GROUP`, `RUNNER_WORKDIR`, `RUNNER_EPHEMERAL`, `RUNNER_DISABLE_UPDATE`,
`RUNNER_GRACEFUL_STOP_TIMEOUT` (900), `ADDITIONAL_PACKAGES` (apt, comma-separated), `ADDITIONAL_FLAGS`
(extra `config.sh` flags), `GITHUB_URL`, `RUNNER_AUTO_LABELS=false` (skip the flavor/OS labels). On SIGTERM
the entrypoint waits for the running job, then stops the listener.

### Adding a flavor

Flavors are directories under `images/`:

```
images/
  Dockerfile              shared build for any apt-based base (BASE_IMAGE, FLAVOR, GITHUB_RUNNER_VERSION)
  ubuntu/flavor.json      {"label": "Ubuntu 26.04", "base": "ubuntu:26.04", "default": true}
  debian/flavor.json      {"label": "Debian 13", "base": "debian:13"}
  minideb/flavor.json     {"label": "minideb (Debian 13)", "base": "bitnami/minideb:trixie"}
```

1. `mkdir images/<name>` (lowercase letters, digits, dashes; up to 63 characters) and write `flavor.json` with `label` (shown
   in the dashboard) and `base` (the image the shared Dockerfile builds on). Exactly one flavor carries
   `"default": true`.
2. If the shared apt-based build does not fit (a non-Debian base, a very different tool set), add your
   own `Dockerfile` next to it. The build context is `images/`, so it can `COPY entrypoint.sh` and
   `COPY apt-install`. It must accept `ARG GITHUB_RUNNER_VERSION` and `ARG FLAVOR`, set
   `ENV RUNNER_FLAVOR=${FLAVOR}` and the labels `corral.flavor` / `corral.runner-version`, install the
   runner under `/actions-runner` and use `entrypoint.sh` as its entrypoint (behind an init such as
   `tini`) — the shared Dockerfile is the reference.
3. `make build-runner FLAVOR=<name>` and `make smoke-runner FLAVOR=<name>` (the listener must start and
   the OS labels must be right), then push. CI discovers the directory, builds and publishes
   `corral/runner:<name>` for amd64 and arm64, and the dashboard offers it as a runtime.

## Images and CI

`.github/workflows/docker-build-push.yml` runs the tests (`.github/workflows/ci.yml`: Go vet, race
tests, golangci-lint, govulncheck, shellcheck, the entrypoint and catalog tests, actionlint, hadolint)
and then builds the controller and every catalogued flavor for amd64 + arm64, always with the latest
`actions/runner` release. Each platform is built natively on its own runner (arm64 on GitHub's arm64
runners, no emulation) and pushed by digest; a merge job then tags one multi-platform image per target
and checks that every tag carries both platforms. Images carry SBOM and provenance attestations.

- pull requests: the tests, then every image is built and smoke-tested; nothing is pushed;
- push to `main`: everything (controller `latest`, `main`, `sha-<commit>`; runner `<flavor>`,
  `<flavor>-<runner version>`, `<flavor>-sha-<commit>`, `latest` for the default flavor);
- `vX.Y.Z` tags: `X.Y.Z` and `X.Y` (runner: `<flavor>-X.Y.Z`, `<flavor>-X.Y`);
- every 6 hours: the runner flavors, only when the latest `actions/runner` release has no image yet;
- Mondays: everything, always (fresh base image digests, OS and Go patches).

It authenticates with the workflow's `GITHUB_TOKEN`; nothing to configure when you fork it — images land
under your own `ghcr.io/<owner>/corral`. To mirror to Docker Hub as well, add the repository variables
`DOCKERHUB_NAMESPACE` (user or organization the images go to) and `DOCKERHUB_USERNAME`, plus the secret
`DOCKERHUB_TOKEN` (an access token with read & write scope); the workflow then also pushes
`<namespace>/corral` and `<namespace>/corral-runner:<flavor>`. Keep the username a variable, not a
secret: GitHub masks secret values everywhere they appear, image names included. Forks without GitHub's
arm64 runners can set the variable `ARM64_RUNNER` to another runner label. Dependabot keeps the actions
and base images current.

## Security notes

- The controller and (by default) the runners have the host's Docker socket: root-equivalent on that
  host. Treat the runner host as part of your CI trust boundary and only run trusted workflows on it,
  or give pools that run untrusted code `docker: none`, or a daemon of their own under Sysbox
  ([Docker in jobs](#docker-in-jobs)); a privileged pool daemon separates data, not privileges.
- The dashboard is unauthenticated by default: keep it behind your firewall, set `ADMIN_PASSWORD`, or
  bind it to `127.0.0.1`. Anyone who can reach it can scale runners and read events. Browsers cannot be
  made to change anything from another site (cross-origin requests that change state are rejected), and
  the page runs under a strict Content-Security-Policy.
- The PAT is only in the controller's environment; registration tokens in runner containers expire after
  one hour and are unset before jobs run.

## Troubleshooting

| Symptom | Check |
|---|---|
| controller exits: `cannot reach the Docker daemon` | `/var/run/docker.sock` must be mounted (see the compose file) |
| event `registration token: github api returned 401/403` | PAT expired or lacks runner permissions for `GITHUB_OWNER` |
| event `pull …: unauthorized` / `manifest unknown` | private registry → set `REGISTRY_USERNAME`/`REGISTRY_PASSWORD`; or the tag does not exist |
| runner shows `unregistered` for minutes | `docker logs <runner>`: `config.sh` output tells you what GitHub rejected |
| GitHub column says `unknown` | GitHub API unreachable; scaling continues, statuses return when it recovers |
| runners keep being `recreated` | they are unhealthy: `docker logs`, usually a token/permission problem at registration |

## Development

```bash
make test                          # Go unit tests, entrypoint tests, flavor catalog tests
make lint                          # golangci-lint, govulncheck, shellcheck, hadolint, actionlint (as in CI)
make build                         # controller + the default runner flavor for the local platform
make build-runner FLAVOR=debian    # one flavor;  make build-runners  builds all of them
make smoke-runner FLAVOR=debian    # start it with registration skipped: listener up, OS labels right
make push TAG=dev                  # multi-arch build + push of everything (make login first)
make runner-version                # latest actions/runner release
```

Run the controller from source against your local Docker:
`cd controller && GITHUB_PAT=… GITHUB_OWNER=… DATA_DIR=/tmp/corral FLAVORS_DIR=../images go run .`

```
controller/   Go service: reconciler.go (the loop), update.go (image checks), docker.go, github.go,
              settings.go + pool.go (settings v2), catalog.go (flavors), web.go + templates/ (UI, API)
images/       Dockerfile (shared), <flavor>/flavor.json, entrypoint.sh, apt-install, test/
scripts/      flavors.sh (catalog discovery for CI and make) + tests
.github/       workflows: docker-build-push.yml (tests, images), ci.yml (tests and linters); dependabot.yml
docker-compose.yml, .env.example, Makefile
```

## Contributing

Issues and pull requests are welcome. Run `make test` (and `make lint`) before opening one; the
entrypoint and catalog tests are hermetic bash, the controller tests use fakes for Docker and GitHub. CI
runs the same checks and builds every image on each pull request. New flavors are the easiest
contribution — see [Adding a flavor](#adding-a-flavor).

## License

Apache License 2.0 – see [LICENSE](LICENSE) and [NOTICE](NOTICE).

Originally created by [FantasticTony](https://ftan.dev); now developed and maintained by
[oease](https://github.com/oeasenet). Runner container design inspired by
[knatnetwork/github-runner](https://github.com/knatnetwork/github-runner).
