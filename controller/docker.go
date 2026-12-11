package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Engine API versions. corral speaks the newest version both sides support:
// the daemon's own (from /_ping), capped at dockerAPIMax, the newest version
// corral is tested against. Before the first Ping, or when the daemon does
// not say, it uses dockerAPIFallback, the oldest version Docker Engine 29
// still accepts. Every field corral reads and writes exists in all of them.
const (
	dockerAPIMax      = "1.56"
	dockerAPIFallback = "1.44"
)

// DockerClient is a minimal Docker Engine API client (only what the
// controller needs), speaking to the daemon over a unix socket or TCP.
type DockerClient struct {
	http    *http.Client
	root    string       // scheme://host, without the version prefix
	version atomic.Value // string: the API version in use
	pinned  bool         // version given by the operator: no negotiation
}

// NewDockerClient accepts DOCKER_HOST-style values: unix:///path,
// tcp://host:port, http(s)://host:port. An empty apiVersion is negotiated
// with the daemon on Ping; a given one is used as is.
func NewDockerClient(host, apiVersion string) (*DockerClient, error) {
	u, err := url.Parse(host)
	if err != nil {
		return nil, fmt.Errorf("invalid docker host %q: %w", host, err)
	}
	transport := &http.Transport{}
	var base string
	switch u.Scheme {
	case "unix":
		sock := u.Path
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		}
		base = "http://docker"
	case "tcp", "http":
		base = "http://" + u.Host
	case "https":
		base = "https://" + u.Host
	default:
		return nil, fmt.Errorf("unsupported docker host %q (use unix:// or tcp://)", host)
	}
	// No client-wide timeout: stops and pulls legitimately take minutes.
	// Callers bound every call with a context.
	c := &DockerClient{http: &http.Client{Transport: transport}, root: base, pinned: apiVersion != ""}
	if apiVersion == "" {
		apiVersion = dockerAPIFallback
	}
	c.version.Store(strings.TrimPrefix(apiVersion, "v"))
	return c, nil
}

// APIVersion is the Engine API version requests use.
func (c *DockerClient) APIVersion() string { return c.version.Load().(string) }

// base is the versioned URL prefix of every API call.
func (c *DockerClient) base() string { return c.root + "/v" + c.APIVersion() }

// negotiateAPIVersion picks the newest version both sides support: the
// daemon's, capped at dockerAPIMax; dockerAPIFallback when the daemon's is
// missing or malformed.
func negotiateAPIVersion(daemon string) string {
	dMajor, dMinor, ok := parseAPIVersion(daemon)
	if !ok {
		return dockerAPIFallback
	}
	maxMajor, maxMinor, _ := parseAPIVersion(dockerAPIMax)
	if c := cmp.Compare(dMajor, maxMajor); c > 0 || (c == 0 && dMinor > maxMinor) {
		return dockerAPIMax
	}
	return daemon
}

// parseAPIVersion splits "major.minor".
func parseAPIVersion(v string) (major, minor int, ok bool) {
	a, b, found := strings.Cut(v, ".")
	if !found {
		return 0, 0, false
	}
	major, err1 := strconv.Atoi(a)
	minor, err2 := strconv.Atoi(b)
	return major, minor, err1 == nil && err2 == nil
}

// closeBody discards what is left of a response and closes it, so the
// connection can be reused.
func closeBody(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
}

// Container is the subset of container information the controller uses.
type Container struct {
	ID           string
	Name         string
	State        string // created, running, restarting, exited, dead, paused
	Status       string // human readable, e.g. "Up 5 minutes (healthy)"
	Health       string // healthy, unhealthy, starting or ""
	Image        string
	ImageID      string
	Labels       map[string]string
	Created      time.Time
	RestartCount int
	ExitCode     int
}

// ContainerSpec describes a container to create.
type ContainerSpec struct {
	Name           string
	Image          string
	Hostname       string
	Cmd            []string // empty: the image's
	Env            []string
	Labels         map[string]string
	Binds          []string
	RestartPolicy  string   // "no", "unless-stopped", ...
	StopTimeout    int      // seconds Docker waits after SIGTERM before SIGKILL
	Privileged     bool     // full access to the host's devices and kernel features
	Runtime        string   // OCI runtime, e.g. sysbox-runc; empty: the daemon's default
	NetworkMode    string   // a network name; empty: the default bridge
	NetworkAliases []string // extra DNS names on NetworkMode
}

// RegistryAuth is sent as X-Registry-Auth when pulling from a private registry.
type RegistryAuth struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// DockerError carries the daemon's status code and message.
type DockerError struct {
	Status  int
	Message string
}

func (e *DockerError) Error() string {
	return fmt.Sprintf("docker api: %d %s: %s", e.Status, http.StatusText(e.Status), e.Message)
}

func isDockerStatus(err error, status int) bool {
	var de *DockerError
	return errors.As(err, &de) && de.Status == status
}

func (c *DockerClient) do(ctx context.Context, method, path string, query url.Values, body any, headers map[string]string) (*http.Response, error) {
	var payload io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		payload = bytes.NewReader(data)
	}
	u := c.base() + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, payload)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docker api %s %s: %w", method, path, err)
	}
	if resp.StatusCode >= 400 {
		defer closeBody(resp)
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
		var msg struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &msg)
		if msg.Message == "" {
			msg.Message = strings.TrimSpace(string(raw))
		}
		return nil, &DockerError{Status: resp.StatusCode, Message: msg.Message}
	}
	return resp, nil
}

func decodeJSON(resp *http.Response, v any) error {
	defer closeBody(resp)
	return json.NewDecoder(resp.Body).Decode(v)
}

// Ping checks that the daemon is reachable and, unless the operator pinned
// one, settles the API version: /_ping is unversioned and answers with the
// daemon's newest version in the API-Version header.
func (c *DockerClient) Ping(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.root+"/_ping", nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("docker api GET /_ping: %w", err)
	}
	defer closeBody(resp)
	if resp.StatusCode >= 400 {
		return &DockerError{Status: resp.StatusCode, Message: "ping failed"}
	}
	if !c.pinned {
		c.version.Store(negotiateAPIVersion(resp.Header.Get("API-Version")))
	}
	return nil
}

func healthFromStatus(status string) string {
	switch {
	case strings.Contains(status, "(healthy)"):
		return "healthy"
	case strings.Contains(status, "(unhealthy)"):
		return "unhealthy"
	case strings.Contains(status, "(health: starting)"):
		return "starting"
	}
	return ""
}

// ListContainers returns all containers (running or not) carrying the label filter, e.g. "key=value".
func (c *DockerClient) ListContainers(ctx context.Context, labelFilter string) ([]Container, error) {
	filters, _ := json.Marshal(map[string][]string{"label": {labelFilter}})
	q := url.Values{"all": {"1"}, "filters": {string(filters)}}
	resp, err := c.do(ctx, http.MethodGet, "/containers/json", q, nil, nil)
	if err != nil {
		return nil, err
	}
	var raw []struct {
		ID      string `json:"Id"`
		Names   []string
		State   string
		Status  string
		Image   string
		ImageID string
		Created int64
		Labels  map[string]string
	}
	if err := decodeJSON(resp, &raw); err != nil {
		return nil, fmt.Errorf("decode container list: %w", err)
	}
	out := make([]Container, 0, len(raw))
	for _, r := range raw {
		name := ""
		if len(r.Names) > 0 {
			name = strings.TrimPrefix(r.Names[0], "/")
		}
		out = append(out, Container{
			ID: r.ID, Name: name, State: r.State, Status: r.Status, Health: healthFromStatus(r.Status),
			Image: r.Image, ImageID: r.ImageID, Labels: r.Labels, Created: time.Unix(r.Created, 0),
		})
	}
	return out, nil
}

// InspectContainer returns details for one container.
func (c *DockerClient) InspectContainer(ctx context.Context, id string) (Container, error) {
	resp, err := c.do(ctx, http.MethodGet, "/containers/"+id+"/json", nil, nil, nil)
	if err != nil {
		return Container{}, err
	}
	var raw struct {
		ID           string `json:"Id"`
		Name         string
		Image        string
		RestartCount int
		Created      string
		State        struct {
			Status   string
			ExitCode int
			Health   *struct{ Status string }
		}
		Config struct {
			Image  string
			Labels map[string]string
		}
	}
	if err := decodeJSON(resp, &raw); err != nil {
		return Container{}, fmt.Errorf("decode container inspect: %w", err)
	}
	created, _ := time.Parse(time.RFC3339Nano, raw.Created)
	out := Container{
		ID: raw.ID, Name: strings.TrimPrefix(raw.Name, "/"), State: raw.State.Status, ExitCode: raw.State.ExitCode,
		Image: raw.Config.Image, ImageID: raw.Image, Labels: raw.Config.Labels, Created: created, RestartCount: raw.RestartCount,
	}
	if raw.State.Health != nil {
		out.Health = raw.State.Health.Status
	}
	return out, nil
}

// CreateContainer creates (but does not start) a container and returns its id.
func (c *DockerClient) CreateContainer(ctx context.Context, spec ContainerSpec) (string, error) {
	type restartPolicy struct {
		Name string
	}
	type endpoint struct {
		Aliases []string `json:",omitempty"`
	}
	type networking struct {
		EndpointsConfig map[string]endpoint
	}
	body := struct {
		Image       string
		Hostname    string            `json:",omitempty"`
		Cmd         []string          `json:",omitempty"`
		Env         []string          `json:",omitempty"`
		Labels      map[string]string `json:",omitempty"`
		StopTimeout *int              `json:",omitempty"`
		HostConfig  struct {
			Binds         []string `json:",omitempty"`
			RestartPolicy restartPolicy
			Privileged    bool   `json:",omitempty"`
			Runtime       string `json:",omitempty"`
			NetworkMode   string `json:",omitempty"`
		}
		NetworkingConfig *networking `json:",omitempty"`
	}{Image: spec.Image, Hostname: spec.Hostname, Cmd: spec.Cmd, Env: spec.Env, Labels: spec.Labels}
	if spec.StopTimeout > 0 {
		t := spec.StopTimeout
		body.StopTimeout = &t
	}
	body.HostConfig.Binds = spec.Binds
	body.HostConfig.Privileged = spec.Privileged
	body.HostConfig.Runtime = spec.Runtime
	body.HostConfig.NetworkMode = spec.NetworkMode
	if spec.NetworkMode != "" && len(spec.NetworkAliases) > 0 {
		body.NetworkingConfig = &networking{EndpointsConfig: map[string]endpoint{spec.NetworkMode: {Aliases: spec.NetworkAliases}}}
	}
	body.HostConfig.RestartPolicy = restartPolicy{Name: spec.RestartPolicy}
	if body.HostConfig.RestartPolicy.Name == "" {
		body.HostConfig.RestartPolicy.Name = "no"
	}

	resp, err := c.do(ctx, http.MethodPost, "/containers/create", url.Values{"name": {spec.Name}}, body, nil)
	if err != nil {
		return "", err
	}
	var created struct {
		ID       string `json:"Id"`
		Warnings []string
	}
	if err := decodeJSON(resp, &created); err != nil {
		return "", fmt.Errorf("decode create response: %w", err)
	}
	return created.ID, nil
}

// StartContainer starts a created container.
func (c *DockerClient) StartContainer(ctx context.Context, id string) error {
	resp, err := c.do(ctx, http.MethodPost, "/containers/"+id+"/start", nil, nil, nil)
	if err != nil {
		if isDockerStatus(err, http.StatusNotModified) {
			return nil // already running
		}
		return err
	}
	closeBody(resp)
	return nil
}

// StopContainer sends SIGTERM and waits up to timeout before Docker kills the container.
func (c *DockerClient) StopContainer(ctx context.Context, id string, timeout time.Duration) error {
	q := url.Values{"t": {strconv.Itoa(int(timeout.Seconds()))}}
	resp, err := c.do(ctx, http.MethodPost, "/containers/"+id+"/stop", q, nil, nil)
	if err != nil {
		if isDockerStatus(err, http.StatusNotModified) || isDockerStatus(err, http.StatusNotFound) {
			return nil // already stopped / gone
		}
		return err
	}
	closeBody(resp)
	return nil
}

// RemoveContainer deletes a container (and its anonymous volumes).
func (c *DockerClient) RemoveContainer(ctx context.Context, id string, force bool) error {
	q := url.Values{"v": {"1"}}
	if force {
		q.Set("force", "1")
	}
	resp, err := c.do(ctx, http.MethodDelete, "/containers/"+id, q, nil, nil)
	if err != nil {
		if isDockerStatus(err, http.StatusNotFound) {
			return nil
		}
		return err
	}
	closeBody(resp)
	return nil
}

// splitImageRef separates "repo:tag" into repository and tag; digests are
// returned whole (Docker resolves them via fromImage alone).
func splitImageRef(ref string) (repo, tag string) {
	if strings.Contains(ref, "@") {
		return ref, ""
	}
	slash := strings.LastIndex(ref, "/")
	colon := strings.LastIndex(ref, ":")
	if colon > slash {
		return ref[:colon], ref[colon+1:]
	}
	return ref, "latest"
}

// PullImage pulls an image, optionally authenticating against its registry.
func (c *DockerClient) PullImage(ctx context.Context, ref string, auth *RegistryAuth) error {
	repo, tag := splitImageRef(ref)
	q := url.Values{"fromImage": {repo}}
	if tag != "" {
		q.Set("tag", tag)
	}
	headers := map[string]string{}
	if auth != nil && auth.Username != "" {
		raw, _ := json.Marshal(auth) //nolint:gosec // G117: the daemon reads the credentials from this header by design
		headers["X-Registry-Auth"] = base64.URLEncoding.EncodeToString(raw)
	}
	resp, err := c.do(ctx, http.MethodPost, "/images/create", q, nil, headers)
	if err != nil {
		return err
	}
	defer closeBody(resp)
	// The response is a stream of JSON progress messages; errors arrive in-band.
	dec := json.NewDecoder(resp.Body)
	for {
		var msg struct {
			Error string `json:"error"`
		}
		if err := dec.Decode(&msg); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("pull %s: read progress stream: %w", ref, err)
		}
		if msg.Error != "" {
			return fmt.Errorf("pull %s: %s", ref, msg.Error)
		}
	}
}

// ImageInfo is the subset of image details the controller uses.
type ImageInfo struct {
	ID     string
	Labels map[string]string
}

// InspectImage returns the local image's id and labels; a zero ImageInfo
// (no error) when the image is not present.
func (c *DockerClient) InspectImage(ctx context.Context, ref string) (ImageInfo, error) {
	resp, err := c.do(ctx, http.MethodGet, "/images/"+ref+"/json", nil, nil, nil)
	if err != nil {
		if isDockerStatus(err, http.StatusNotFound) {
			return ImageInfo{}, nil
		}
		return ImageInfo{}, err
	}
	var img struct {
		ID     string `json:"Id"`
		Config struct {
			Labels map[string]string
		}
	}
	if err := decodeJSON(resp, &img); err != nil {
		return ImageInfo{}, fmt.Errorf("decode image inspect: %w", err)
	}
	return ImageInfo{ID: img.ID, Labels: img.Config.Labels}, nil
}

// CreateVolume creates a named local volume; creating one that exists is a
// no-op (the daemon returns the existing volume).
func (c *DockerClient) CreateVolume(ctx context.Context, name string, labels map[string]string) error {
	body := struct {
		Name   string
		Labels map[string]string `json:",omitempty"`
	}{Name: name, Labels: labels}
	resp, err := c.do(ctx, http.MethodPost, "/volumes/create", nil, body, nil)
	if err != nil {
		return err
	}
	closeBody(resp)
	return nil
}

// EnsureNetwork creates a bridge network unless one with that name exists.
func (c *DockerClient) EnsureNetwork(ctx context.Context, name string, labels map[string]string) error {
	resp, err := c.do(ctx, http.MethodGet, "/networks/"+url.PathEscape(name), nil, nil, nil)
	if err == nil {
		closeBody(resp)
		return nil
	}
	if !isDockerStatus(err, http.StatusNotFound) {
		return err
	}
	body := struct {
		Name   string
		Driver string
		Labels map[string]string `json:",omitempty"`
	}{Name: name, Driver: "bridge", Labels: labels}
	resp, err = c.do(ctx, http.MethodPost, "/networks/create", nil, body, nil)
	if err != nil {
		if isDockerStatus(err, http.StatusConflict) {
			return nil // created meanwhile
		}
		return err
	}
	closeBody(resp)
	return nil
}

// RemoveNetwork deletes a network; a missing one is not an error.
func (c *DockerClient) RemoveNetwork(ctx context.Context, name string) error {
	resp, err := c.do(ctx, http.MethodDelete, "/networks/"+url.PathEscape(name), nil, nil, nil)
	if err != nil {
		if isDockerStatus(err, http.StatusNotFound) {
			return nil
		}
		return err
	}
	closeBody(resp)
	return nil
}
