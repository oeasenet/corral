# syntax=docker/dockerfile:1

# The shared runner build: any apt-based base, same tooling everywhere. Flavors
# are the directories under images/ with a flavor.json ("base" becomes
# BASE_IMAGE, the directory name becomes FLAVOR); a flavor that needs something
# else ships its own Dockerfile next to its flavor.json (build context: images/).
# Bump GITHUB_RUNNER_VERSION (or pass --build-arg) to move to a new runner
# release; CI resolves the latest release automatically.
ARG BASE_IMAGE=ubuntu:26.04
ARG GITHUB_RUNNER_VERSION=2.339.0

# ---- fetch the runner for the target architecture ---------------------------
# Runs natively on the build host; it only downloads and unpacks a tarball.
FROM --platform=$BUILDPLATFORM ${BASE_IMAGE} AS runner-download

ARG GITHUB_RUNNER_VERSION
ARG TARGETARCH

RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates curl \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /actions-runner
RUN case "${TARGETARCH}" in \
        amd64) RUNNER_ARCH=x64 ;; \
        arm64) RUNNER_ARCH=arm64 ;; \
        *) echo "unsupported TARGETARCH: ${TARGETARCH}" >&2; exit 1 ;; \
    esac \
    && curl -fsSL --retry 3 -o runner.tar.gz \
        "https://github.com/actions/runner/releases/download/v${GITHUB_RUNNER_VERSION}/actions-runner-linux-${RUNNER_ARCH}-${GITHUB_RUNNER_VERSION}.tar.gz" \
    && tar -xzf runner.tar.gz \
    && rm runner.tar.gz

# ---- runtime image ----------------------------------------------------------
FROM ${BASE_IMAGE}

ARG GITHUB_RUNNER_VERSION
ARG FLAVOR=ubuntu

# UTF-8 without generating locales (C.UTF-8 is built into glibc), and apt
# that never stops to ask, for the build and for jobs alike.
ENV LANG=C.UTF-8 \
    DEBIAN_FRONTEND=noninteractive

COPY --chmod=0755 apt-install /usr/local/sbin/apt-install

# General-purpose build tooling for workflows (the same list in every flavor).
# tini is the container's init (PID 1): it forwards SIGTERM to the entrypoint
# and reaps the orphaned processes jobs leave behind. zstd makes actions/cache
# compress with zstd instead of gzip.
RUN apt-install \
        ca-certificates curl wget gnupg lsb-release tzdata locales tini \
        sudo jq git git-lfs openssh-client rsync file less tree time \
        zip unzip tar gzip xz-utils zstd bzip2 \
        iputils-ping dnsutils netcat-openbsd procps psmisc iproute2 \
        build-essential pkg-config cmake ninja-build clang make autoconf automake libtool gettext perl \
        libssl-dev libcurl4-gnutls-dev zlib1g-dev libffi-dev libyaml-dev \
        python3 python3-pip python3-venv python3-dev pipx

# add-apt-repository for workflows that add PPAs; Ubuntu has it, Debian 13 does not.
RUN apt-get update \
    && { apt-get install -y --no-install-recommends software-properties-common \
         || echo "software-properties-common is not available on this base; skipping" >&2; } \
    && rm -rf /var/lib/apt/lists/*

# From the vendors' own apt repositories, so they track upstream releases:
#  - Docker CLI + buildx + compose plugins (no daemon) for this distribution
#    (ubuntu or debian; minideb is Debian underneath). Mount the host's
#    /var/run/docker.sock into the container to let jobs build.
#  - GitHub CLI (gh), which many workflows call.
RUN . /etc/os-release \
    && arch=$(dpkg --print-architecture) \
    && install -m 0755 -d /etc/apt/keyrings \
    && curl -fsSL --retry 3 "https://download.docker.com/linux/${ID}/gpg" -o /etc/apt/keyrings/docker.asc \
    && curl -fsSL --retry 3 https://cli.github.com/packages/githubcli-archive-keyring.gpg -o /etc/apt/keyrings/githubcli-archive-keyring.gpg \
    && chmod a+r /etc/apt/keyrings/docker.asc /etc/apt/keyrings/githubcli-archive-keyring.gpg \
    && echo "deb [arch=${arch} signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/${ID} ${VERSION_CODENAME} stable" \
        > /etc/apt/sources.list.d/docker.list \
    && echo "deb [arch=${arch} signed-by=/etc/apt/keyrings/githubcli-archive-keyring.gpg] https://cli.github.com/packages stable main" \
        > /etc/apt/sources.list.d/github-cli.list \
    && apt-install docker-ce-cli docker-buildx-plugin docker-compose-plugin gh

ENV RUNNER_HOME=/actions-runner \
    RUNNER_ALLOW_RUNASROOT=1 \
    RUNNER_FLAVOR=${FLAVOR} \
    GITHUB_RUNNER_VERSION=${GITHUB_RUNNER_VERSION}

WORKDIR /actions-runner
COPY --from=runner-download /actions-runner/ ./
# The runner's own dependency installer uses apt too; give it the same patience.
RUN attempt=1; until ./bin/installdependencies.sh; do \
        [ "$attempt" -lt 3 ] || exit 1; attempt=$((attempt + 1)); sleep 20; \
    done \
    && rm -rf /var/lib/apt/lists/*

COPY --chmod=0755 entrypoint.sh /usr/local/bin/entrypoint.sh

# Healthy once the listener process is up (registration can take a while on
# first start, especially with ADDITIONAL_PACKAGES).
HEALTHCHECK --interval=30s --timeout=10s --start-period=120s --retries=3 \
    CMD ["pgrep", "-f", "Runner.Listener"]

# Metadata last, so changing it does not rebuild the layers above. The controller
# reads corral.flavor and corral.runner-version from the containers.
LABEL org.opencontainers.image.source="https://github.com/oeasenet/corral" \
      org.opencontainers.image.description="corral runner image, ${FLAVOR} flavor: GitHub Actions self-hosted runner with Docker CLI and build tooling" \
      org.opencontainers.image.licenses="Apache-2.0" \
      corral.flavor="${FLAVOR}" \
      corral.runner-version="${GITHUB_RUNNER_VERSION}"

ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/entrypoint.sh"]
