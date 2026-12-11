package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
)

// A pool with Docker "pool" gets a Docker daemon of its own: a docker:dind
// container the controller runs next to the pool's runners, so their jobs can
// build and run containers without the host's socket, and pools cannot reach
// each other's images, build cache or containers.
//
//   - It serves its API only on a unix socket in a volume shared with the
//     pool's runners (DOCKER_HOST points at it); nothing listens on TCP.
//   - /var/lib/docker is a named volume: images and build cache outlive
//     runner and daemon recreation.
//   - Runners keep their work directories in a volume the daemon mounts at
//     the same path, so `docker run -v "$PWD":…` in a job sees the checkout.
//   - Daemon and runners share a network of the pool's own on which the
//     daemon is called "docker": a port a job publishes is docker:<port>.
//
// dind needs --privileged, which leaves a job that can start privileged
// containers a way onto the host; POOL_DOCKER_RUNTIME (e.g. sysbox-runc)
// runs it unprivileged instead. The daemon is replaced (new image or
// settings) only while none of the pool's runners is busy.

const (
	defaultPoolDockerImage = "docker:dind"
	daemonSocketDir        = "/run/corral-docker"
	daemonSocket           = daemonSocketDir + "/docker.sock"
	daemonWorkDir          = "/corral-work"
	daemonNetworkAlias     = "docker"

	labelDaemon  = labelPrefix + "daemon" // on daemon containers, which are not runners (no corral.managed)
	labelDocker  = labelPrefix + "docker" // on runner containers wired to their pool's daemon: "pool"
	daemonFilter = labelDaemon + "=true"
)

// poolDocker names the Docker objects that belong to a pool's own daemon.
type poolDocker struct {
	Container  string // the daemon
	Network    string // shared by the daemon and the pool's runners
	DataVolume string // /var/lib/docker: images, build cache
	RunVolume  string // the API socket
	WorkVolume string // the runners' work directories
}

func (r *Reconciler) poolDocker(pool string) poolDocker {
	base := r.cfg.NamePrefix + "-" + pool
	return poolDocker{
		Container:  base + "-docker",
		Network:    base,
		DataVolume: base + "-docker",
		RunVolume:  base + "-docker-run",
		WorkVolume: base + "-work",
	}
}

// daemonImage is the image of the pools' own daemons.
func (r *Reconciler) daemonImage() string {
	if r.cfg.PoolDockerImage != "" {
		return r.cfg.PoolDockerImage
	}
	return defaultPoolDockerImage
}

// daemonGeneration identifies the shape of a daemon container; one with
// another generation is replaced once its pool is idle.
func (r *Reconciler) daemonGeneration() string {
	shape := struct {
		Image, Runtime string
		Layout         int // bump when daemonSpec changes shape
	}{r.daemonImage(), r.cfg.PoolDockerRuntime, 1}
	data, _ := json.Marshal(shape)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8])
}

func (r *Reconciler) daemonSpec(pool string) ContainerSpec {
	d := r.poolDocker(pool)
	spec := ContainerSpec{
		Name:     d.Container,
		Image:    r.daemonImage(),
		Hostname: d.Container,
		// "dockerd" first: the image's entrypoint then adds no TCP listener.
		Cmd: []string{"dockerd", "--host=unix://" + daemonSocket},
		Labels: map[string]string{
			labelDaemon:     "true",
			labelPool:       pool,
			labelTarget:     r.cfg.Target.String(),
			labelGeneration: r.daemonGeneration(),
		},
		Binds: []string{
			d.DataVolume + ":/var/lib/docker",
			d.RunVolume + ":" + daemonSocketDir,
			d.WorkVolume + ":" + daemonWorkDir,
		},
		RestartPolicy:  "unless-stopped",
		StopTimeout:    30,
		NetworkMode:    d.Network,
		NetworkAliases: []string{daemonNetworkAlias},
	}
	if r.cfg.PoolDockerRuntime != "" {
		spec.Runtime = r.cfg.PoolDockerRuntime
	} else {
		spec.Privileged = true
	}
	return spec
}

// wirePoolDocker points a runner of a pool with its own daemon at it.
func (r *Reconciler) wirePoolDocker(spec *ContainerSpec, pool, runner string) {
	d := r.poolDocker(pool)
	spec.Binds = append(spec.Binds, d.RunVolume+":"+daemonSocketDir, d.WorkVolume+":"+daemonWorkDir)
	// After extra_env: a pool's own daemon wins over a DOCKER_HOST set there.
	spec.Env = mergeEnv(spec.Env,
		"DOCKER_HOST=unix://"+daemonSocket,
		"RUNNER_WORKDIR="+path.Join(daemonWorkDir, runner),
		"RUNNER_WORKDIR_CLEANUP=true", // the shared volume outlives the runner
	)
	spec.NetworkMode = d.Network
	spec.Labels[labelDocker] = DockerPool
}

// listDaemons returns this controller's pool daemons by pool name.
func (r *Reconciler) listDaemons(ctx context.Context) (map[string]Container, error) {
	cs, err := r.docker.ListContainers(ctx, daemonFilter)
	if err != nil {
		return nil, err
	}
	out := map[string]Container{}
	for _, c := range cs {
		if c.Labels[labelTarget] == r.cfg.Target.String() && c.Labels[labelPool] != "" {
			out[c.Labels[labelPool]] = c
		}
	}
	return out, nil
}

// ensurePoolDaemon keeps the daemon of a pool with Docker "pool" running and
// current. runners are the pool's runner containers; ghKnown says whether
// gh is a complete view of which runners are busy.
func (r *Reconciler) ensurePoolDaemon(ctx context.Context, p Pool, daemon *Container, runners []Container, gh map[string]Runner, ghKnown bool) error {
	img, err := r.ensureImage(ctx, r.daemonImage())
	if err != nil {
		return fmt.Errorf("daemon image %s: %w", r.daemonImage(), err)
	}
	if daemon != nil {
		switch {
		case isStale(*daemon, r.daemonGeneration(), img.ID):
			// No graceful way to swap a daemon under a running job: wait for an idle pool.
			if !ghKnown || anyBusy(runners, gh) {
				return nil
			}
			r.events.Infof("pool %s: replacing its Docker daemon (new image or settings); its images and build cache stay", p.Name)
			if err := r.docker.RemoveContainer(ctx, daemon.ID, true); err != nil {
				return fmt.Errorf("remove outdated daemon: %w", err)
			}
		case daemon.State == "running" || daemon.State == "restarting":
			return nil
		default: // created, exited, dead, paused
			if err := r.docker.StartContainer(ctx, daemon.ID); err == nil {
				r.events.Warnf("pool %s: its Docker daemon was %s; started it again", p.Name, daemon.State)
				return nil
			}
			if err := r.docker.RemoveContainer(ctx, daemon.ID, true); err != nil {
				return fmt.Errorf("remove broken daemon: %w", err)
			}
		}
	}

	d := r.poolDocker(p.Name)
	labels := map[string]string{labelPool: p.Name, labelTarget: r.cfg.Target.String()}
	if err := r.docker.EnsureNetwork(ctx, d.Network, labels); err != nil {
		return fmt.Errorf("network %s: %w", d.Network, err)
	}
	for _, v := range []string{d.DataVolume, d.RunVolume, d.WorkVolume} {
		if err := r.docker.CreateVolume(ctx, v, labels); err != nil {
			return fmt.Errorf("volume %s: %w", v, err)
		}
	}
	spec := r.daemonSpec(p.Name)
	id, err := r.docker.CreateContainer(ctx, spec)
	if err != nil {
		return fmt.Errorf("create daemon %s: %w", d.Container, err)
	}
	if err := r.docker.StartContainer(ctx, id); err != nil {
		_ = r.docker.RemoveContainer(ctx, id, true)
		return fmt.Errorf("start daemon %s: %w", d.Container, err)
	}
	mode := "privileged"
	if spec.Runtime != "" {
		mode = "runtime " + spec.Runtime
	}
	r.events.Infof("pool %s: started its own Docker daemon %s (%s, %s)", p.Name, d.Container, spec.Image, mode)
	return nil
}

// retireDaemons removes the daemons of pools that no longer want one, once
// no runner wired to them is left (drained, orphaned or otherwise). Their
// volumes stay, so switching back keeps the images and build cache.
func (r *Reconciler) retireDaemons(ctx context.Context, s Settings, daemons map[string]Container, runners []Container) {
	for pool, daemon := range daemons {
		if p, ok := s.Pool(pool); ok && p.normalized().Docker == DockerPool {
			continue
		}
		inUse := false
		for _, c := range runners {
			if c.Labels[labelPool] == pool && c.Labels[labelDocker] == DockerPool {
				inUse = true
				break
			}
		}
		if inUse {
			continue
		}
		if err := r.docker.RemoveContainer(ctx, daemon.ID, true); err != nil {
			r.events.Errorf("pool %s: remove its Docker daemon: %v", pool, err)
			continue
		}
		d := r.poolDocker(pool)
		if err := r.docker.RemoveNetwork(ctx, d.Network); err != nil {
			r.events.Warnf("pool %s: remove network %s: %v", pool, d.Network, err)
		}
		r.events.Infof("pool %s: removed its Docker daemon; volumes %s and %s keep its data until you delete them", pool, d.DataVolume, d.WorkVolume)
	}
}

// anyBusy reports whether GitHub shows one of the containers running a job.
func anyBusy(cs []Container, gh map[string]Runner) bool {
	for _, c := range cs {
		if g, ok := gh[runnerName(c)]; ok && g.Busy {
			return true
		}
	}
	return false
}

// needsDaemonImage reports whether any pool runs its own daemon.
func needsDaemonImage(s Settings) bool {
	for _, p := range s.Pools {
		if p.normalized().Docker == DockerPool {
			return true
		}
	}
	return false
}
