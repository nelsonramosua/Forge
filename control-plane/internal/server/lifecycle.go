package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"forge/control-plane/internal/config"
	"forge/control-plane/internal/forgeyaml"
	"forge/control-plane/internal/proxy"
	"forge/control-plane/internal/store"
)

const (
	reconcileInterval = 30 * time.Second
	// Used instead while an app fails its probes or the routes could not be updated.
	recheckInterval   = 5 * time.Second
	maxFailedProbes   = 3
	stopRetryInterval = 30 * time.Second
	maxRetryAttempts  = 3
	// An app that runs this long gets its retries back. It has to be longer than an app can keep crashing before the launcher gives up, which is five runs of less than 10 minutes.
	stableAfter         = time.Hour
	maxConcurrentProbes = 16
	portProbeTimeout    = 200 * time.Millisecond
	taskEventRetention  = 30 * 24 * time.Hour
)

// schedulerLoop is Forge's small control loop: retry due work, assign new work, end abandoned work, compare the state with reality and prune old logs.
func (s *Server) schedulerLoop(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.SchedulerTick)
	defer ticker.Stop()
	if err := s.syncRoutes(ctx); err != nil {
		log.Printf("route sync: %v", err)
	}
	var lastPrune time.Time
	lastReconcile := time.Now()
	step := func(name string, err error) {
		if err != nil && ctx.Err() == nil {
			log.Printf("%s: %v", name, err)
		}
	}
	for {
		now := time.Now()
		step("retry failed deployments", s.retryDueFailedDeployments(ctx, now))
		step("scheduler", s.schedulePending(ctx))
		step("stale work sweep", s.sweepStaleWork(ctx, now))
		if since := now.Sub(lastReconcile); since >= reconcileInterval || (since >= recheckInterval && s.needsRecheck()) {
			step("deployment reconciliation", s.reconcileRunningDeployments(ctx))
			lastReconcile = now
		}
		if now.Sub(lastPrune) >= 24*time.Hour {
			err := s.store.PruneTaskEventsBefore(ctx, now.Add(-taskEventRetention))
			step("task event retention", err)
			if err == nil {
				lastPrune = now
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// announce publishes changed deployments and updates the routes if one of them started or stopped serving. The change itself is already stored, so a route error is only logged; the control loop tries again.
func (s *Server) announce(ctx context.Context, changed []store.Deployment) {
	routes := false
	for _, deployment := range changed {
		s.hub.publish("deployment", map[string]interface{}{
			"id": deployment.ID, "status": deployment.Status, "agent_id": deployment.AssignedAgentID, "host": deployment.Host, "target_port": deployment.TargetPort,
		})
		if deployment.Status == "failed" {
			s.failures.Add(1)
		}
		switch deployment.Status {
		case "running", "stopping", "failed":
			routes = true
		}
	}
	if !routes {
		return
	}
	if err := s.syncRoutes(ctx); err != nil {
		log.Printf("route sync: %v", err)
	}
}

// syncRoutes points every app at its newest running deployment. Older ones stop only after that, so an app stays reachable while Caddy cannot be updated.
func (s *Server) syncRoutes(ctx context.Context) error {
	var running []store.Deployment
	err := s.proxy.Sync(ctx, func(ctx context.Context) ([]proxy.Route, error) {
		var err error
		if running, err = s.store.LatestRunningDeploymentPerApp(ctx); err != nil {
			return nil, err
		}
		domains, err := s.store.Domains(ctx)
		if err != nil {
			return nil, err
		}
		var routes []proxy.Route
		for _, deployment := range running {
			agent, ok := s.cfg.AgentByID(deployment.AssignedAgentID)
			if !ok || deployment.TargetPort <= 0 || deployment.Host == "" {
				continue
			}
			routes = append(routes, proxy.Route{App: deployment.AppName, Hosts: append([]string{deployment.Host}, domains[deployment.AppName]...), Dial: net.JoinHostPort(agent.Address, strconv.Itoa(deployment.TargetPort))})
		}
		return routes, nil
	})
	s.routesStale.Store(err != nil)
	if err != nil {
		return err
	}
	for _, deployment := range running {
		if s.probeFailures(deployment.ID) > 0 {
			continue // An older deployment may be needed again soon.
		}
		stopped, err := s.store.StopOlder(ctx, deployment)
		if err != nil {
			return err
		}
		// These no longer have a route, so there is nothing more to update.
		for _, old := range stopped {
			s.hub.publish("deployment", map[string]interface{}{"id": old.ID, "status": old.Status})
		}
	}
	return nil
}

func (s *Server) needsRecheck() bool {
	s.probesMu.Lock()
	defer s.probesMu.Unlock()
	return len(s.probes) > 0 || s.routesStale.Load()
}

func (s *Server) probeFailures(id int64) int {
	s.probesMu.Lock()
	defer s.probesMu.Unlock()
	return s.probes[id]
}

// countProbe records a probe and returns how many failed in a row.
func (s *Server) countProbe(id int64, healthy bool) int {
	s.probesMu.Lock()
	defer s.probesMu.Unlock()
	if healthy {
		delete(s.probes, id)
		return 0
	}
	s.probes[id]++
	return s.probes[id]
}

// reconcileRunningDeployments compares stored state with reality: a process can exit and Caddy can lose its routes without anyone telling the control plane.
func (s *Server) reconcileRunningDeployments(ctx context.Context) error {
	deployments, err := s.store.ListDeploymentsByStatus(ctx, "running")
	if err != nil {
		return err
	}
	var changed []store.Deployment
	seen := make(map[int64]bool, len(deployments))
	for i, probe := range s.probeAll(ctx, deployments) {
		deployment, result := deployments[i], probe.result
		seen[deployment.ID] = true
		if probe.err != nil {
			return probe.err
		}
		if result.healthy {
			s.countProbe(deployment.ID, true)
			if err := s.store.SetDeploymentHealthObservation(ctx, deployment.ID, "healthy", ""); err != nil {
				return err
			}
			if err := s.store.ForgetFailures(ctx, deployment.ID, time.Now().Add(-stableAfter)); err != nil {
				return err
			}
			continue
		}
		if err := s.store.SetDeploymentHealthObservation(ctx, deployment.ID, "unhealthy", result.reason); err != nil {
			return err
		}
		if result.unknown || s.countProbe(deployment.ID, false) < maxFailedProbes {
			continue
		}
		log.Printf("deployment %d (%s) failed %d health probes in a row: %s", deployment.ID, deployment.AppName, maxFailedProbes, result.reason)
		failed, err := s.store.FailDeployment(ctx, deployment.ID, "running", result.reason, true)
		if err != nil {
			return err
		}
		s.countProbe(deployment.ID, true)
		changed = append(changed, failed...)
	}
	s.probesMu.Lock()
	for id := range s.probes {
		if !seen[id] {
			delete(s.probes, id)
		}
	}
	s.probesMu.Unlock()
	if len(changed) > 0 {
		s.announce(ctx, changed)
		return nil
	}
	return s.syncRoutes(ctx)
}

type probe struct {
	result probeResult
	err    error
}

// probeAll probes many apps at once, so that slow ones do not add up and hold up the control loop.
func (s *Server) probeAll(ctx context.Context, deployments []store.Deployment) []probe {
	probes := make([]probe, len(deployments))
	slots := make(chan struct{}, maxConcurrentProbes)
	var wait sync.WaitGroup
	for i := range deployments {
		slots <- struct{}{}
		wait.Go(func() {
			defer func() { <-slots }()
			probes[i].result, probes[i].err = s.probeDeployment(ctx, deployments[i])
		})
	}
	wait.Wait()
	return probes
}

// probeResult is unknown if nothing can be said about the app, for example because its agent is offline while the app may still be serving. That never fails a deployment.
type probeResult struct {
	healthy bool
	unknown bool
	reason  string
}

// probeDeployment sends one request with the timeout of the manifest, which is what the agent allowed when the app started.
func (s *Server) probeDeployment(ctx context.Context, deployment store.Deployment) (probeResult, error) {
	agent, ok, err := s.enrolledAgent(ctx, deployment.AssignedAgentID)
	if err != nil {
		return probeResult{}, err
	}
	if !ok {
		return probeResult{unknown: true, reason: "assigned agent is missing"}, nil
	}
	if s.cfg.OnlineWindow > 0 && time.Since(agent.LastSeen) > s.cfg.OnlineWindow {
		return probeResult{unknown: true, reason: "assigned agent is offline"}, nil
	}
	if deployment.TargetPort <= 0 {
		return probeResult{reason: "no target port"}, nil
	}
	var appConfig forgeyaml.Config
	if err := json.Unmarshal([]byte(deployment.ConfigJSON), &appConfig); err != nil {
		return probeResult{reason: "invalid deployment config"}, nil
	}
	timeout := min(max(time.Duration(durationMillis(appConfig.Health.Timeout))*time.Millisecond, 100*time.Millisecond), forgeyaml.MaxHealthTimeout)
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, "http://"+net.JoinHostPort(agent.Address, strconv.Itoa(deployment.TargetPort))+appConfig.Health.Path, nil)
	if err != nil {
		return probeResult{reason: "invalid health path"}, nil
	}
	resp, err := healthClient.Do(req)
	if ctx.Err() != nil {
		return probeResult{}, ctx.Err()
	}
	if err != nil {
		return probeResult{reason: err.Error()}, nil
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
	_ = resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusBadRequest {
		return probeResult{reason: fmt.Sprintf("health returned HTTP %d", resp.StatusCode)}, nil
	}
	return probeResult{healthy: true}, nil
}

// healthClient does not follow redirects. An app chooses where they point, and the control plane reaches services that the app cannot.
var healthClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// sweepStaleWork ends work that nobody will finish and repeats stops that did not succeed.
func (s *Server) sweepStaleWork(ctx context.Context, now time.Time) error {
	if s.cfg.TaskLeaseTimeout > 0 {
		changed, err := s.store.ExpireTasks(ctx, now.Add(-s.cfg.TaskLeaseTimeout))
		if err != nil {
			return err
		}
		s.announce(ctx, changed)
	}
	busy, err := s.store.AgentsWithWork(ctx)
	if err != nil {
		return err
	}
	for _, agentID := range busy {
		if _, ok := s.cfg.AgentByID(agentID); ok {
			continue
		}
		log.Printf("agent %s is no longer enrolled; ending its work", agentID)
		changed, err := s.store.ForgetAgent(ctx, agentID)
		if err != nil {
			return err
		}
		s.announce(ctx, changed)
	}
	return s.store.QueueMissingStops(ctx, now.Add(-stopRetryInterval))
}

func (s *Server) schedulePending(ctx context.Context) error {
	deployments, err := s.store.ListDeploymentsByStatus(ctx, "pending")
	if err != nil || len(deployments) == 0 {
		return err
	}
	agents, err := s.store.OnlineAgents(ctx, time.Now().Add(-s.cfg.OnlineWindow))
	if err != nil {
		return err
	}
	activeTasks, err := s.store.ActiveTaskCountsByAgent(ctx)
	if err != nil {
		return err
	}
	scheduled := 0
	for _, deployment := range deployments {
		if scheduled >= s.cfg.MaxScheduleBatch {
			return nil
		}
		var appConfig forgeyaml.Config
		reason := ""
		if err := json.Unmarshal([]byte(deployment.ConfigJSON), &appConfig); err != nil {
			reason = "invalid deployment config"
		} else if owned, err := s.ownsAppName(ctx, deployment); err != nil {
			return err
		} else if !owned {
			reason = store.ErrAppOwned.Error()
		}
		if reason != "" {
			changed, err := s.store.FailDeployment(ctx, deployment.ID, "pending", reason, false)
			if err != nil {
				return err
			}
			s.announce(ctx, changed)
			continue
		}
		// Scheduling is based on the latest heartbeat capacity snapshot plus a per-agent active-task cap to avoid piling builds onto one worker.
		eligible := s.eligibleAgents(agents, appConfig.Name)
		if appConfig.Data {
			if eligible, err = s.agentsWithData(ctx, eligible, deployment); err != nil {
				return err
			}
		}
		agent, ok := chooseAgent(agentsWithTaskCapacity(eligible, activeTasks, s.cfg.MaxTasksPerAgent), appConfig.Resources.CPU, appConfig.Resources.MemoryBytes)
		if !ok {
			continue
		}
		payload, err := s.taskPayload(ctx, deployment, appConfig)
		if err != nil {
			return err
		}
		payloadJSON, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		changed, err := s.store.AssignDeployment(ctx, deployment.ID, agent.ID, string(payloadJSON))
		if errors.Is(err, store.ErrWrongState) || errors.Is(err, store.ErrDataElsewhere) {
			continue // It was cancelled in the meantime, or has to wait for its worker.
		}
		if err != nil {
			return err
		}
		activeTasks[agent.ID]++
		scheduled++
		s.announce(ctx, changed)
	}
	return nil
}

func (s *Server) retryDueFailedDeployments(ctx context.Context, now time.Time) error {
	failed, err := s.store.FailedCurrentDeployments(ctx)
	if err != nil {
		return err
	}
	for _, deployment := range failed {
		state, ok, err := s.store.DeploymentRetryStateByDeploymentID(ctx, deployment.ID)
		if err != nil {
			return err
		}
		if !ok || state.AttemptCount > maxRetryAttempts || now.Before(state.NextRetryAt) {
			continue
		}
		changed, err := s.store.QueueDeploymentRetry(ctx, deployment.ID)
		if errors.Is(err, store.ErrStopPending) || errors.Is(err, store.ErrNotNewest) || errors.Is(err, store.ErrWrongState) {
			continue
		}
		if err != nil {
			return err
		}
		s.announce(ctx, changed)
	}
	return nil
}

// runTask chooses the port of an app and returns it with the payload that starts it. The manifest's run.port is only a default for local use; the control plane owns the real one and the agent passes it as PORT.
func (s *Server) runTask(ctx context.Context, deployment store.Deployment, agent config.Agent) (int, string, error) {
	var appConfig forgeyaml.Config
	if err := json.Unmarshal([]byte(deployment.ConfigJSON), &appConfig); err != nil {
		return 0, "", err
	}
	used, err := s.store.UsedTargetPorts(ctx, agent.ID)
	if err != nil {
		return 0, "", err
	}
	deployment.TargetPort, err = chooseDeploymentPortForAgent(deployment.ID, used, s.cfg.AppPortStart, s.cfg.AppPortEnd, agent.Address)
	if err != nil {
		return 0, "", fmt.Errorf("%w: %v", errNoPort, err)
	}
	payload, err := s.taskPayload(ctx, deployment, appConfig)
	if err != nil {
		return 0, "", err
	}
	payloadJSON, err := json.Marshal(payload)
	return deployment.TargetPort, string(payloadJSON), err
}

var errNoPort = errors.New("no port for the app")

// finishTask stores the result of a task and what follows from it. After an error nothing was stored, and the agent reports again.
func (s *Server) finishTask(ctx context.Context, agent config.Agent, task store.Task, outcome store.Outcome) error {
	if outcome.Succeeded && task.Type == "build" {
		deployment, ok, err := s.store.GetDeployment(ctx, task.DeploymentID)
		if err != nil || !ok {
			return err
		}
		outcome.Port, outcome.RunPayload, err = s.runTask(ctx, deployment, agent)
		if errors.Is(err, errNoPort) {
			outcome.Succeeded, outcome.Message = false, err.Error()
		} else if err != nil {
			return err
		}
	}
	changed, err := s.store.FinishTask(ctx, task.ID, outcome)
	if errors.Is(err, store.ErrTaskAlreadyCompleted) {
		return nil
	}
	if err != nil {
		return err
	}
	s.announce(ctx, changed)
	return nil
}
