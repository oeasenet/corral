package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// RunnerImageRepo is where CI publishes the runner flavors (tag = runtime).
const RunnerImageRepo = "ghcr.io/oeasenet/corral/runner"

// DefaultRunnerImage is the image of the default (ubuntu) runtime.
const DefaultRunnerImage = RunnerImageRepo + ":ubuntu"

// LegacyRunnerImage is what version-1 settings pointed at; it stays an alias of ubuntu.
const LegacyRunnerImage = RunnerImageRepo + ":latest"

const (
	maxRunnerCount             = 200
	defaultGracefulStopSeconds = 900
)

// CacheMountPath is where a pool's shared cache (CacheVolume) appears in its runners.
const CacheMountPath = "/cache"

// How a pool's runners reach Docker (Pool.Docker).
const (
	DockerHost = "host" // the host's daemon, through its socket (root-equivalent on the host)
	DockerNone = "none" // no Docker at all
	DockerPool = "pool" // a daemon of the pool's own, run by the controller (daemon.go)
)

// cacheEnv points tools whose caches are safe to share between concurrent
// jobs at the shared cache. A pool's extra_env can override or extend it.
var cacheEnv = []string{
	"CORRAL_CACHE_DIR=" + CacheMountPath,
	"GOCACHE=" + CacheMountPath + "/go-build",
	"GOMODCACHE=" + CacheMountPath + "/go-mod",
	"GOLANGCI_LINT_CACHE=" + CacheMountPath + "/golangci-lint",
	"npm_config_cache=" + CacheMountPath + "/npm",
	"PIP_CACHE_DIR=" + CacheMountPath + "/pip",
}

// Pool names are short because they are embedded in runner names; flavor
// names (images/<name>, image tags) may be longer. scripts/flavors.sh enforces
// the same rule for flavors. Volume names follow Docker's own rule.
var (
	poolNamePattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,23}$`)
	flavorNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	volumeNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]+$`)
)

// Pool is one group of identical runners: a runtime environment plus the
// options that shape its containers. Name is the key and never changes.
type Pool struct {
	Name                string `json:"name"`
	Runtime             string `json:"runtime"`
	Image               string `json:"image"`
	Count               int    `json:"count"`
	Labels              string `json:"labels"`
	Group               string `json:"group"`
	Ephemeral           bool   `json:"ephemeral"`
	Docker              string `json:"docker"`        // DockerHost, DockerNone or DockerPool
	DockerSocket        bool   `json:"docker_socket"` // the field Docker replaces: true exactly for DockerHost
	WorkBase            string `json:"work_base"`
	ExtraEnv            string `json:"extra_env"`
	GracefulStopSeconds int    `json:"graceful_stop_seconds"`
	// CacheVolume is a Docker volume name or an absolute host path mounted at
	// CacheMountPath in every runner of the pool; empty disables it.
	CacheVolume string `json:"cache_volume"`
}

// EffectiveImage is the image the pool's containers run: the override when
// set, otherwise the CI-built image of the runtime. Empty for a custom
// runtime without an image.
func (p Pool) EffectiveImage() string {
	if img := strings.TrimSpace(p.Image); img != "" {
		return img
	}
	if p.Runtime == "" || p.Runtime == "custom" {
		return ""
	}
	return RunnerImageRepo + ":" + p.Runtime
}

// Validate rejects a pool the controller cannot act on.
func (p Pool) Validate() error {
	if !poolNamePattern.MatchString(p.Name) {
		return fmt.Errorf("pool name %q must be 1-24 lowercase letters, digits or dashes", p.Name)
	}
	if p.Runtime != "custom" && !flavorNamePattern.MatchString(p.Runtime) {
		return fmt.Errorf("pool %s: runtime %q must be a flavor name (lowercase letters, digits, dashes) or \"custom\"", p.Name, p.Runtime)
	}
	if p.EffectiveImage() == "" {
		return fmt.Errorf("pool %s: a custom runtime needs an image", p.Name)
	}
	switch p.Docker {
	case "", DockerHost, DockerNone, DockerPool: // "" is derived from DockerSocket on normalization
	default:
		return fmt.Errorf("pool %s: docker must be %q, %q or %q", p.Name, DockerHost, DockerNone, DockerPool)
	}
	if p.Docker == DockerPool && p.WorkBase != "" {
		return fmt.Errorf("pool %s: a pool with its own Docker daemon shares its work directories with it already; leave the work base empty", p.Name)
	}
	if p.Count < 0 || p.Count > maxRunnerCount {
		return fmt.Errorf("pool %s: count must be between 0 and %d", p.Name, maxRunnerCount)
	}
	if p.GracefulStopSeconds < 0 {
		return fmt.Errorf("pool %s: graceful stop seconds cannot be negative", p.Name)
	}
	if p.WorkBase != "" && (!filepath.IsAbs(p.WorkBase) || strings.Contains(p.WorkBase, ":")) {
		return fmt.Errorf("pool %s: work base must be an absolute host path without ':'", p.Name)
	}
	if err := validateCacheVolume(p.CacheVolume); err != nil {
		return fmt.Errorf("pool %s: %w", p.Name, err)
	}
	for _, kv := range p.ExtraEnvList() {
		key, _, ok := strings.Cut(kv, "=")
		if !ok || !envKeyPattern.MatchString(key) {
			return fmt.Errorf("pool %s: extra env entry %q must look like KEY=value", p.Name, kv)
		}
		if reservedEnv[key] {
			return fmt.Errorf("pool %s: extra env %s is managed by the controller", p.Name, key)
		}
	}
	return nil
}

// validateCacheVolume accepts "", a Docker volume name or an absolute host path.
func validateCacheVolume(v string) error {
	switch {
	case v == "":
		return nil
	case strings.HasPrefix(v, "/"):
		if strings.Contains(v, ":") || filepath.Clean(v) == "/" {
			return fmt.Errorf("cache volume %q: a host path must not be / or contain ':'", v)
		}
		return nil
	case volumeNamePattern.MatchString(v):
		return nil
	}
	return fmt.Errorf("cache volume %q must be a Docker volume name (letters, digits, '_', '.', '-'; 2+ characters) or an absolute host path", v)
}

// CacheIsVolume reports whether CacheVolume names a Docker volume (not a host path).
func (p Pool) CacheIsVolume() bool {
	return p.CacheVolume != "" && !strings.HasPrefix(p.CacheVolume, "/")
}

// Generation identifies the shape of a container built from this pool;
// containers with a different generation are replaced. Name and count are
// deliberately excluded. Fields added after the first release are omitted
// while empty, so upgrading the controller does not roll existing runners.
func (p Pool) Generation() string {
	ownDaemon := ""
	if p.Docker == DockerPool {
		ownDaemon = DockerPool
	}
	shape := struct {
		Image, Labels, Group    string
		Ephemeral, DockerSocket bool
		WorkBase, ExtraEnv      string
		GracefulStopSeconds     int
		CacheVolume             string `json:",omitempty"`
		Docker                  string `json:",omitempty"` // only "pool": host/none are DockerSocket
	}{p.EffectiveImage(), normalizeLabels(p.Labels), p.Group, p.Ephemeral, p.DockerSocket, p.WorkBase, p.ExtraEnv, p.GracefulStopSeconds, p.CacheVolume, ownDaemon}
	data, _ := json.Marshal(shape)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8])
}

// ExtraEnvList returns ExtraEnv as KEY=VALUE entries, one per non-empty line.
func (p Pool) ExtraEnvList() []string {
	var out []string
	for _, line := range strings.Split(p.ExtraEnv, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

// LabelList returns the configured labels as a slice (nil when empty).
func (p Pool) LabelList() []string {
	labels := normalizeLabels(p.Labels)
	if labels == "" {
		return nil
	}
	return strings.Split(labels, ",")
}

// normalized trims and lower-cases what users type.
func (p Pool) normalized() Pool {
	p.Name = strings.TrimSpace(p.Name)
	p.Runtime = strings.ToLower(strings.TrimSpace(p.Runtime))
	p.Image = strings.TrimSpace(p.Image)
	p.Labels = normalizeLabels(p.Labels)
	p.Group = strings.TrimSpace(p.Group)
	p.WorkBase = strings.TrimSpace(p.WorkBase)
	p.CacheVolume = strings.TrimSpace(p.CacheVolume)
	p.Docker = strings.ToLower(strings.TrimSpace(p.Docker))
	if p.Docker == "" {
		p.Docker = DockerNone
		if p.DockerSocket {
			p.Docker = DockerHost
		}
	}
	p.DockerSocket = p.Docker == DockerHost
	return p
}
