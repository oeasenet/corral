// Command controller (corral) runs a fleet of GitHub Actions self-hosted runner
// containers on the local Docker host: it registers them with GitHub, keeps
// the desired number running, replaces outdated or broken ones and removes
// them cleanly, with a small web UI for runtime control.
//
// Required environment: GITHUB_PAT and GITHUB_OWNER (or RUNNER_REGISTER_TO).
// Everything else is optional; see README.md.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

func main() {
	log.SetFlags(log.LstdFlags)
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck(os.Getenv("PORT")))
	}
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

// healthcheck asks the running controller's /health endpoint and returns the
// process exit status (0 healthy, 1 not). It is the image's HEALTHCHECK, so
// the image needs no HTTP client of its own.
func healthcheck(port string) int {
	if port == "" {
		port = "8080"
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		fmt.Fprintf(os.Stderr, "healthcheck: invalid PORT %q\n", port)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(n)+"/health", nil) //nolint:gosec // G704: loopback only, port validated above
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // G704: same request
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer closeBody(resp)
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "health: %s\n", resp.Status)
		return 1
	}
	return 0
}

// run starts the controller and blocks until SIGINT/SIGTERM or a server error.
func run() error {
	cfg, err := loadControllerConfig(os.Environ())
	if err != nil {
		return fmt.Errorf("configuration error: %w", err)
	}

	docker, err := NewDockerClient(cfg.DockerHost, cfg.DockerAPIVersion)
	if err != nil {
		return fmt.Errorf("docker: %w", err)
	}
	pingCtx, cancelPing := context.WithTimeout(context.Background(), 10*time.Second)
	err = docker.Ping(pingCtx)
	cancelPing()
	if err != nil {
		return fmt.Errorf("cannot reach the Docker daemon at %s (is /var/run/docker.sock mounted into this container?): %w", cfg.DockerHost, err)
	}
	log.Printf("docker: %s, Engine API %s", cfg.DockerHost, docker.APIVersion())

	store, err := LoadSettings(filepath.Join(cfg.DataDir, "settings.json"), SettingsFromEnv(os.Environ()))
	if err != nil {
		return fmt.Errorf("settings: %w", err)
	}
	flavors, err := LoadFlavors(cfg.FlavorsDir)
	if err != nil {
		log.Printf("flavor catalog: skipping unusable entries: %v", err)
	}
	cfg.Flavors = flavors
	if len(flavors) == 0 {
		log.Printf("flavor catalog: nothing in %s; only custom images can be configured (set FLAVORS_DIR)", cfg.FlavorsDir)
	} else {
		log.Printf("flavor catalog: %d flavors from %s", len(flavors), cfg.FlavorsDir)
	}

	github := NewGitHubClient(cfg.GitHubAPI, cfg.PAT, cfg.Target)
	events := NewEventLog(200)
	rec := NewReconciler(docker, github, store, cfg.ControllerConfig, events)
	srv, err := NewServer(rec, cfg.AdminPassword)
	if err != nil {
		return err
	}

	settings := store.Get()
	events.Infof("corral %s: target %s, %d pool(s), %d runners desired, automatic updates %v (every %s)",
		version, cfg.Target, len(settings.Pools), settings.TotalCount(), settings.AutoUpdate, shortDuration(cfg.UpdateInterval))
	for _, p := range settings.Pools {
		events.Infof("pool %s: runtime %s, image %s, %d runners", p.Name, p.Runtime, p.EffectiveImage(), p.Count)
	}
	if cfg.AdminPassword == "" {
		log.Print("dashboard authentication is off (set ADMIN_PASSWORD to require a login)")
	} else {
		log.Print("dashboard authentication is on (user: admin)")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go rec.Run(ctx)

	httpServer := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	errCh := make(chan error, 1)
	go func() { errCh <- httpServer.ListenAndServe() }()
	log.Printf("dashboard listening on %s", httpServer.Addr)

	var serveErr error
	select {
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			serveErr = fmt.Errorf("server error: %w", err)
		}
	case <-ctx.Done():
		log.Print("shutdown signal received")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = httpServer.Shutdown(shutdownCtx)
		cancel()
	}

	// Runners keep working without the controller; give in-flight drains a
	// moment, the next start reconciles whatever is left.
	done := make(chan struct{})
	go func() { rec.WaitForDrains(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		log.Print("drains still in progress; they will be picked up on the next start")
	}
	return serveErr
}
