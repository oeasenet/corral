package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
)

func poolDockerSettings(count int) Settings {
	s := baseSettings(count)
	s.Pools[0].Docker = DockerPool
	return s
}

// daemonOf returns the daemon container of a pool and its creation spec.
func daemonOf(d *fakeDockerAPI, pool string) (*Container, ContainerSpec) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for id, c := range d.containers {
		if c.Labels[labelDaemon] == "true" && c.Labels[labelPool] == pool {
			cp := *c
			return &cp, d.specs[id]
		}
	}
	return nil, ContainerSpec{}
}

func daemonCount(d *fakeDockerAPI) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, c := range d.containers {
		if c.Labels[labelDaemon] == "true" {
			n++
		}
	}
	return n
}

func runnerSpecs(d *fakeDockerAPI) []ContainerSpec {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []ContainerSpec
	for id, c := range d.containers {
		if c.Labels[labelManaged] == "true" {
			out = append(out, d.specs[id])
		}
	}
	return out
}

func TestPoolDocker_StartsADaemonAndWiresTheRunnersToIt(t *testing.T) {
	r, d, _ := newTestReconciler(t, poolDockerSettings(2))
	reconcile(t, r)

	daemon, spec := daemonOf(d, "ubuntu")
	if daemon == nil || daemon.State != "running" {
		t.Fatalf("the pool's daemon must be running: %+v", daemon)
	}
	if spec.Name != "corral-ubuntu-docker" || spec.Image != defaultPoolDockerImage || !spec.Privileged || spec.Runtime != "" {
		t.Errorf("daemon spec: %+v", spec)
	}
	if !slices.Equal(spec.Cmd, []string{"dockerd", "--host=unix:///run/corral-docker/docker.sock"}) {
		t.Errorf("the daemon must listen on the shared socket only: %v", spec.Cmd)
	}
	for _, b := range []string{"corral-ubuntu-docker:/var/lib/docker", "corral-ubuntu-docker-run:/run/corral-docker", "corral-ubuntu-work:/corral-work"} {
		if !slices.Contains(spec.Binds, b) {
			t.Errorf("daemon binds %v lack %s", spec.Binds, b)
		}
	}
	if spec.NetworkMode != "corral-ubuntu" || !slices.Equal(spec.NetworkAliases, []string{"docker"}) || spec.RestartPolicy != "unless-stopped" {
		t.Errorf("daemon network %q aliases %v restart %q", spec.NetworkMode, spec.NetworkAliases, spec.RestartPolicy)
	}
	if spec.Labels[labelManaged] != "" || spec.Labels[labelPool] != "ubuntu" || spec.Labels[labelTarget] != "example-org" {
		t.Errorf("a daemon is not a runner: labels %v", spec.Labels)
	}
	if _, ok := d.networks["corral-ubuntu"]; !ok {
		t.Errorf("network not created: %v", d.networks)
	}
	for _, v := range []string{"corral-ubuntu-docker", "corral-ubuntu-docker-run", "corral-ubuntu-work"} {
		if _, ok := d.volumes[v]; !ok {
			t.Errorf("volume %s not created: %v", v, d.volumes)
		}
	}

	runners := runnerSpecs(d)
	if len(runners) != 2 {
		t.Fatalf("expected 2 runners next to the daemon, got %d", len(runners))
	}
	for _, rs := range runners {
		if slices.ContainsFunc(rs.Binds, func(b string) bool { return strings.HasSuffix(b, ":/var/run/docker.sock") }) {
			t.Errorf("%s must not get the host's socket: %v", rs.Name, rs.Binds)
		}
		if !slices.Contains(rs.Binds, "corral-ubuntu-docker-run:/run/corral-docker") || !slices.Contains(rs.Binds, "corral-ubuntu-work:/corral-work") {
			t.Errorf("%s binds %v", rs.Name, rs.Binds)
		}
		for key, want := range map[string]string{
			"DOCKER_HOST": "unix:///run/corral-docker/docker.sock", "RUNNER_WORKDIR": "/corral-work/" + rs.Name, "RUNNER_WORKDIR_CLEANUP": "true",
		} {
			if got, _ := envValue(rs.Env, key); got != want {
				t.Errorf("%s env %s: %q, want %q", rs.Name, key, got, want)
			}
		}
		if rs.NetworkMode != "corral-ubuntu" || rs.Labels[labelDocker] != DockerPool || rs.Privileged {
			t.Errorf("%s: network %q labels %v privileged %v", rs.Name, rs.NetworkMode, rs.Labels, rs.Privileged)
		}
	}

	reconcile(t, r)
	if daemonCount(d) != 1 || len(runnerSpecs(d)) != 2 {
		t.Errorf("a second pass must change nothing: %d daemons, %d runners", daemonCount(d), len(runnerSpecs(d)))
	}
	snap, _ := r.Snapshot(context.Background())
	if pv := snap.Pools[0]; pv.DockerDaemon != "running" || pv.DockerDaemonOutdated || len(pv.Runners) != 2 {
		t.Errorf("snapshot: daemon %q outdated %v runners %d", pv.DockerDaemon, pv.DockerDaemonOutdated, len(pv.Runners))
	}
}

func TestPoolDocker_RuntimeRunsTheDaemonUnprivileged(t *testing.T) {
	r, d, _ := newTestReconciler(t, poolDockerSettings(1))
	r.cfg.PoolDockerRuntime = "sysbox-runc"
	r.cfg.PoolDockerImage = "registry.example/dind:29"
	reconcile(t, r)
	_, spec := daemonOf(d, "ubuntu")
	if spec.Privileged || spec.Runtime != "sysbox-runc" || spec.Image != "registry.example/dind:29" {
		t.Errorf("daemon spec: privileged %v runtime %q image %q", spec.Privileged, spec.Runtime, spec.Image)
	}
}

func TestPoolDocker_StartsAStoppedDaemonAgain(t *testing.T) {
	r, d, _ := newTestReconciler(t, poolDockerSettings(1))
	reconcile(t, r)
	daemon, _ := daemonOf(d, "ubuntu")
	d.mu.Lock()
	d.containers[daemon.ID].State = "exited"
	d.mu.Unlock()
	reconcile(t, r)
	again, _ := daemonOf(d, "ubuntu")
	if again.ID != daemon.ID || again.State != "running" {
		t.Errorf("the same daemon must be started again: %+v", again)
	}
}

func TestPoolDocker_ReplacesAnOutdatedDaemonOnlyWhileThePoolIsIdle(t *testing.T) {
	r, d, g := newTestReconciler(t, poolDockerSettings(1))
	reconcile(t, r)
	old, _ := daemonOf(d, "ubuntu")
	runner := runnerSpecs(d)[0].Name
	g.mu.Lock()
	g.runners = []Runner{{ID: 7, Name: runner, Status: "online", Busy: true}}
	g.mu.Unlock()

	d.mu.Lock()
	d.imageIDs[defaultPoolDockerImage] = "sha256:newer-dind" // the hourly check pulled a new image
	d.mu.Unlock()
	reconcile(t, r)
	if cur, _ := daemonOf(d, "ubuntu"); cur.ID != old.ID {
		t.Fatal("a daemon must not be replaced under a running job")
	}
	if snap, _ := r.Snapshot(context.Background()); !snap.Pools[0].DockerDaemonOutdated {
		t.Error("the dashboard must show the daemon as outdated")
	}

	g.mu.Lock()
	g.listErr = errors.New("github down")
	g.runners[0].Busy = false
	g.mu.Unlock()
	reconcile(t, r)
	if cur, _ := daemonOf(d, "ubuntu"); cur.ID != old.ID {
		t.Fatal("without GitHub nobody knows whether a job is running: keep the daemon")
	}

	g.mu.Lock()
	g.listErr = nil
	g.mu.Unlock()
	reconcile(t, r)
	cur, _ := daemonOf(d, "ubuntu")
	if cur == nil || cur.ID == old.ID || cur.ImageID != "sha256:newer-dind" {
		t.Fatalf("an idle pool's outdated daemon must be replaced: %+v", cur)
	}
	if !slices.Contains(d.removed, old.ID) {
		t.Error("the old daemon must be removed")
	}
}

func TestPoolDocker_DaemonOutlivesItsRunnersOnlyAsLongAsNeeded(t *testing.T) {
	r, d, _ := newTestReconciler(t, poolDockerSettings(1))
	reconcile(t, r)
	if _, err := r.settings.Update(func(s *Settings) error {
		p, _ := s.Pool("ubuntu")
		p.Docker = DockerHost
		s.SetPool(p)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The wired runner is rolled; until it is gone the daemon stays.
	d.stopBlock = make(chan struct{})
	reconcile(t, r)
	if daemon, _ := daemonOf(d, "ubuntu"); daemon == nil {
		t.Fatal("the daemon must stay while a runner wired to it drains")
	}
	close(d.stopBlock)
	r.WaitForDrains()
	reconcile(t, r)
	if daemon, _ := daemonOf(d, "ubuntu"); daemon != nil {
		t.Errorf("the daemon must be removed once no runner uses it: %+v", daemon)
	}
	if _, ok := d.networks["corral-ubuntu"]; ok {
		t.Error("its network must be removed too")
	}
	if _, ok := d.volumes["corral-ubuntu-docker"]; !ok {
		t.Error("its data volume must stay")
	}
	for _, rs := range runnerSpecs(d) {
		if !slices.Contains(rs.Binds, "/var/run/docker.sock:/var/run/docker.sock") || rs.NetworkMode != "" {
			t.Errorf("the replacement runner must use the host's socket: %v %q", rs.Binds, rs.NetworkMode)
		}
	}
}

func TestPoolDocker_DeletedPoolRetiresItsDaemonAfterItsRunners(t *testing.T) {
	r, d, _ := newTestReconciler(t, poolDockerSettings(1))
	reconcile(t, r)
	if _, err := r.settings.Update(func(s *Settings) error { s.RemovePool("ubuntu"); return nil }); err != nil {
		t.Fatal(err)
	}
	reconcile(t, r) // the orphan starts draining
	r.WaitForDrains()
	reconcile(t, r)
	if daemon, _ := daemonOf(d, "ubuntu"); daemon != nil || len(runnerSpecs(d)) != 0 {
		t.Errorf("daemon %+v, runners %d", daemon, len(runnerSpecs(d)))
	}
}

func TestPoolDocker_PullsTheDaemonImageToo(t *testing.T) {
	r, d, _ := newTestReconciler(t, poolDockerSettings(1))
	if err := r.PullAndRoll(context.Background(), "ubuntu"); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(d.pulled, defaultPoolDockerImage) {
		t.Errorf("pull & roll of a pool with its own daemon must pull %s: %v", defaultPoolDockerImage, d.pulled)
	}
	if got := r.imagesToPull(baseSettings(1)); slices.Contains(got, defaultPoolDockerImage) {
		t.Errorf("no pool runs a daemon, yet %v", got)
	}
}

func TestPool_DockerModeNormalizationAndValidation(t *testing.T) {
	for _, tc := range []struct {
		in         Pool
		docker     string
		hostSocket bool
	}{
		{Pool{DockerSocket: true}, DockerHost, true},
		{Pool{DockerSocket: false}, DockerNone, false},
		{Pool{Docker: " Pool ", DockerSocket: true}, DockerPool, false},
		{Pool{Docker: "none", DockerSocket: true}, DockerNone, false},
		{Pool{Docker: "host"}, DockerHost, true},
	} {
		n := tc.in.normalized()
		if n.Docker != tc.docker || n.DockerSocket != tc.hostSocket {
			t.Errorf("%+v: docker %q socket %v, want %q %v", tc.in, n.Docker, n.DockerSocket, tc.docker, tc.hostSocket)
		}
	}
	p := goodPool()
	p.Docker = "remote"
	if err := p.Validate(); err == nil {
		t.Error("an unknown docker mode must be rejected")
	}
	p.Docker, p.WorkBase = DockerPool, "/srv/gha"
	if err := p.Validate(); err == nil {
		t.Error("a work base makes no sense with the pool's own daemon")
	}
	if s := SettingsFromEnv([]string{"RUNNER_DOCKER=pool", "RUNNER_DOCKER_SOCKET=true"}); s.normalized().Pools[0].Docker != DockerPool {
		t.Errorf("RUNNER_DOCKER: %+v", s.Pools[0])
	}
}

func TestPool_GenerationOfHostAndNoneUnchangedByDockerMode(t *testing.T) {
	host := goodPool()
	if host.normalized().Generation() != host.Generation() {
		t.Error("normalizing a host pool must not change its generation")
	}
	none := goodPool()
	none.DockerSocket = false
	if none.normalized().Generation() != none.Generation() {
		t.Error("normalizing a pool without Docker must not change its generation")
	}
	own := goodPool()
	own.Docker = DockerPool
	if own.normalized().Generation() == none.normalized().Generation() {
		t.Error("a pool with its own daemon must differ from one without Docker")
	}
}

func TestAPI_PutPoolDockerModeAndLegacySocketField(t *testing.T) {
	h, r, _, _ := newTestServer(t, "")
	docker := func() (string, bool) { p, _ := r.settings.Get().Pool("ubuntu"); return p.Docker, p.DockerSocket }
	if m, sock := docker(); m != DockerHost || !sock {
		t.Fatalf("default: %s %v", m, sock)
	}
	if rec := request(t, h, http.MethodPut, "/api/pools/ubuntu", `{"docker":"pool"}`, ""); rec.Code != http.StatusOK {
		t.Fatalf("set pool: %d %s", rec.Code, rec.Body.String())
	}
	if m, sock := docker(); m != DockerPool || sock {
		t.Errorf("after docker=pool: %s %v", m, sock)
	}
	// An older client that only knows docker_socket still switches it.
	if rec := request(t, h, http.MethodPut, "/api/pools/ubuntu", `{"docker_socket":true}`, ""); rec.Code != http.StatusOK {
		t.Fatalf("legacy: %d %s", rec.Code, rec.Body.String())
	}
	if m, sock := docker(); m != DockerHost || !sock {
		t.Errorf("after docker_socket=true: %s %v", m, sock)
	}
	if rec := request(t, h, http.MethodPut, "/api/pools/ubuntu", `{"docker":"none","docker_socket":true}`, ""); rec.Code != http.StatusOK {
		t.Fatalf("both: %d", rec.Code)
	}
	if m, _ := docker(); m != DockerNone {
		t.Errorf("docker wins over docker_socket: %s", m)
	}
	if rec := request(t, h, http.MethodPut, "/api/pools/ubuntu", `{"docker":"vm"}`, ""); rec.Code != http.StatusBadRequest {
		t.Errorf("invalid mode: %d", rec.Code)
	}
	if rec := request(t, h, http.MethodPut, "/api/pools/fresh", `{"docker":"pool","count":0}`, ""); rec.Code != http.StatusOK {
		t.Errorf("new pool with its own daemon: %d %s", rec.Code, rec.Body.String())
	}
}

func TestLoadSettings_DerivesDockerModeForOlderFiles(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/settings.json"
	old := `{"version":2,"auto_update":true,"pools":[{"name":"ubuntu","runtime":"ubuntu","count":1,"docker_socket":false,"graceful_stop_seconds":900}]}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := LoadSettings(path, Settings{})
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := st.Get().Pool("ubuntu"); p.Docker != DockerNone || p.DockerSocket {
		t.Errorf("derived %q %v", p.Docker, p.DockerSocket)
	}
}
