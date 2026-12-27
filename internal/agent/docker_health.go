package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

type expectedService struct {
	image     string
	count     int
	job       bool
	health    bool
	versioned bool
}

// Use the resolved model. Unlike the file used for discovery, it leaves out
// inactive profiles and has the actual images for this release.
func resolveServices(ctx context.Context, s wire.DockerSpec, vars []wire.EnvVar) (map[string]expectedService, error) {
	var project struct {
		Services map[string]struct {
			Image       string
			Scale       *int
			Deploy      struct{ Replicas *int }
			DependsOn   map[string]struct{ Condition string } `json:"depends_on"`
			Healthcheck struct {
				Disable bool
				Test    []string
			}
		}
	}
	b, err := compose(ctx, s.DockerRef, vars, "config", "--format", "json").Output()
	if err != nil {
		return nil, fmt.Errorf("cannot resolve active Compose services: %w", err)
	}
	if err = json.Unmarshal(b, &project); err != nil {
		return nil, fmt.Errorf("cannot read active Compose services: %w", err)
	}
	jobs := map[string]bool{}
	for _, svc := range project.Services {
		for name, dep := range svc.DependsOn {
			if dep.Condition == "service_completed_successfully" {
				jobs[name] = true
			}
		}
	}
	plan := make(map[string]expectedService)
	live := 0
	for name, svc := range project.Services {
		count := 1
		if svc.Scale != nil {
			count = *svc.Scale
		} else if svc.Deploy.Replicas != nil {
			count = *svc.Deploy.Replicas
		}
		if count == 0 {
			continue
		}
		job := name == s.Migrate || jobs[name]
		if !job {
			live++
		}
		if name == s.Migrate && !jobs[name] {
			// compose run --rm leaves no container.
			count = 0
		}
		hc := svc.Healthcheck
		plan[name] = expectedService{image: svc.Image, count: count, job: job, health: !hc.Disable && len(hc.Test) > 0 && hc.Test[0] != "NONE"}
	}
	if live == 0 {
		return nil, errors.New("Compose has no active long-running service")
	}
	return plan, nil
}

func deploymentServices(ctx context.Context, s wire.DockerSpec, vars []wire.EnvVar) (map[string]expectedService, error) {
	plan, err := resolveServices(ctx, s, vars)
	if err != nil {
		return nil, err
	}
	// A typo in the version variable, or one used only by a disabled
	// profile, would otherwise let an unchanged deployment pass.
	if s.VersionVar != "" {
		f, err := readCompose(ctx, s.DockerRef)
		if err != nil {
			return nil, err
		}
		want := value(vars, s.VersionVar)
		found := false
		for name, svc := range plan {
			got, _ := matchImage(f.Services[name].Image, svc.image)
			if want != "" && got[s.VersionVar] == want {
				svc.versioned = true
				plan[name] = svc
				found = found || !svc.job
			}
		}
		if !found {
			return nil, fmt.Errorf("no active service image resolves %s to the requested version", s.VersionVar)
		}
	}
	return plan, nil
}

// Pull only images belonging to the requested version. Compose run and up
// can both recreate an unchanged database when its local tag has moved.
// Leave healthy dependencies alone. On first install, or when dependencies
// need starting, Compose still has to bring them up in the declared order.
func releaseTargets(ctx context.Context, s wire.DockerSpec, vars []wire.EnvVar, was []inspected) (pull, change []string, err error) {
	if s.VersionVar == "" {
		return nil, nil, nil
	}
	plan, err := deploymentServices(ctx, s, vars)
	if err != nil {
		return nil, nil, err
	}
	fixed := make(map[string]expectedService)
	needsInit := false
	for name, svc := range plan {
		if svc.job && svc.count > 0 {
			needsInit = true
		}
		if svc.versioned && name != s.Migrate {
			pull = append(pull, name)
		} else if !svc.job {
			fixed[name] = svc
		}
	}
	slices.Sort(pull)
	if len(fixed) > 0 && !needsInit {
		if _, _, err := checkContainers(fixed, was); err == nil {
			return pull, pull, nil
		}
	}
	// A missing dependency or an init job requires Compose's normal
	// ordering. Stop first if that could also replace a running service
	// whose tag now points to a different local image.
	for _, c := range was {
		name := c.Config.Labels[serviceKey]
		svc, ok := fixed[name]
		if !ok || c.State.Status != "running" || svc.image == "" || svc.image != c.Config.Image {
			continue
		}
		id, err := run(ctx, "docker", "image", "inspect", "--format", "{{.Id}}", svc.image)
		if err != nil || strings.TrimSpace(id) != c.Image {
			return nil, nil, fmt.Errorf("cannot safely start dependencies: check the local image for running service %s", name)
		}
	}
	return pull, nil, nil
}

type dockerInstance struct {
	started  string
	restarts int
}

// Check every replica, even when an operator scaled a service above its default.
func checkContainers(plan map[string]expectedService, in []inspected) (map[string]dockerInstance, string, error) {
	counts := map[string]int{}
	builds := map[string]string{}
	instances := map[string]dockerInstance{}
	for _, c := range in {
		name := c.Config.Labels[serviceKey]
		want, ok := plan[name]
		if !ok {
			continue
		}
		counts[name]++
		if want.image != "" && c.Config.Image != want.image {
			return nil, "", fmt.Errorf("%s runs %s, expected %s", name, c.Config.Image, want.image)
		}
		if id, seen := builds[c.Config.Image]; seen && id != c.Image {
			return nil, "", fmt.Errorf("%s runs a different build of %s", name, c.Config.Image)
		}
		builds[c.Config.Image] = c.Image
		st := c.State
		if want.job && st.Status == "exited" && st.ExitCode == 0 {
			continue
		}
		if st.Status != "running" || want.job {
			return nil, c.ID, fmt.Errorf("%s is %s (exit code %d)", name, st.Status, st.ExitCode)
		}
		if st.Health == nil && want.health {
			return nil, c.ID, fmt.Errorf("%s has no Docker health result", name)
		}
		if st.Health != nil && st.Health.Status != "healthy" {
			return nil, c.ID, fmt.Errorf("%s is %s", name, st.Health.Status)
		}
		instances[c.ID] = dockerInstance{c.State.StartedAt, c.RestartCount}
	}
	for name, want := range plan {
		if counts[name] < want.count {
			return nil, "", fmt.Errorf("%s has %d of %d required containers", name, counts[name], want.count)
		}
	}
	return instances, "", nil
}

func checkEndpoint(ctx context.Context, client *http.Client, address string) error {
	req, err := http.NewRequestWithContext(ctx, "GET", address, nil)
	if err != nil {
		return err
	}
	res, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("%s doesn't answer", address)
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("%s answers %d", address, res.StatusCode)
	}
	return nil
}

func dockerHealthy(ctx context.Context, s wire.DockerSpec, vars []wire.EnvVar, line func(string)) error {
	return verifyContainers(ctx, s, vars, line, true)
}

// Existing deployments must already be stable. Only newly started ones get a warmup period.
func verifyContainers(ctx context.Context, s wire.DockerSpec, vars []wire.EnvVar, line func(string), warmup bool) error {
	plan, err := deploymentServices(ctx, s, vars)
	if err != nil {
		return err
	}
	hc := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer hc.CloseIdleConnections()
	check, cancel := context.WithTimeout(ctx, time.Duration(s.HealthSecs)*time.Second)
	defer cancel()
	var previous map[string]dockerInstance
	var last error
	var bad string
	good := 0
	for {
		l, err := containers(check, s.Project)
		var in []inspected
		if err == nil {
			in, err = inspect(check, l)
		}
		var current map[string]dockerInstance
		if err == nil {
			current, bad, err = checkContainers(plan, in)
		}
		if err == nil && s.Health != "" {
			err = checkEndpoint(check, hc, s.Health)
		}
		if err != nil {
			if !warmup {
				return err
			}
			good = 0
			last = err
		} else {
			if !maps.Equal(current, previous) {
				good = 0
			}
			good++
			previous = current
			if good >= 3 {
				line(fmt.Sprintf("%d running containers are stable", len(current)))
				if s.Health != "" {
					line(s.Health + " answers")
				}
				return nil
			}
			last = errors.New("the services did not stay healthy for three consecutive checks")
		}
		select {
		case <-check.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if bad != "" {
				if out, err := exec.CommandContext(ctx, "docker", "logs", "--tail", "20", bad).CombinedOutput(); err == nil {
					for l := range strings.Lines(string(out)) {
						line(strings.TrimRight(l, "\r\n"))
					}
				}
			}
			return last
		case <-time.After(2 * time.Second):
		}
	}
}
