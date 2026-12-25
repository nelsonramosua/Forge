package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"forge/control-plane/internal/config"
	"forge/control-plane/internal/store"
)

// worker plays the agent against the HTTP API and the operator beside it.
type worker struct {
	t       *testing.T
	srv     *Server
	handler http.Handler
	st      *store.Store
	id      string
	token   string
	data    bool
}

func newWorker(t *testing.T, caddyURL string) *worker {
	t.Helper()
	path := filepath.Join(t.TempDir(), "forge.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := New(config.Config{
		AdminToken: "admin-token", BaseDomain: "nforge.space", DefaultAgentRoot: "/tmp/forge-agent/apps", OnlineWindow: time.Hour, CaddyAdminURL: caddyURL,
		AppPortStart: 21000, AppPortEnd: 21999, MaxScheduleBatch: 10, MaxTasksPerAgent: 10,
		Agents: []config.Agent{testAgent("worker-1", "agent-token"), testAgent("worker-2", "other-agent-token")},
	}, st, nil)
	w := &worker{t: t, srv: srv, handler: srv.routes(context.Background()), st: st, id: "worker-1", token: "agent-token"}
	w.register()
	return w
}

func (w *worker) register() {
	w.t.Helper()
	if res := doJSON(w.handler, http.MethodPost, "/api/v1/agents/register", registerBody(w.id), w.token); res.Code != http.StatusOK {
		w.t.Fatalf("register: %d %s", res.Code, res.Body)
	}
}

// push creates a deployment as a webhook would, and hands it to an agent if one is free.
func (w *worker) push() int64 {
	w.t.Helper()
	manifest := testForgeConfigJSON(w.t, "app")
	if w.data {
		manifest = strings.Replace(manifest, `"data":false`, `"data":true`, 1)
	}
	d, err := w.st.CreateDeploymentForRepo(context.Background(), "example/app", "", store.Deployment{
		AppName: "app", RepoURL: "https://github.com/example/app.git", CommitSHA: strings.Repeat("1", 40), Branch: "main", ConfigJSON: manifest, Host: "app.nforge.space",
	})
	if err != nil {
		w.t.Fatal(err)
	}
	w.schedule()
	return d.ID
}

func (w *worker) schedule() {
	w.t.Helper()
	if err := w.srv.schedulePending(context.Background()); err != nil {
		w.t.Fatal(err)
	}
}

// poll returns the next task as "build", "run" or "stop" with its IDs, or an empty kind.
func (w *worker) poll() (kind string, task int64, deployment int64) {
	w.t.Helper()
	res := doJSON(w.handler, http.MethodGet, "/api/v1/agents/"+w.id+"/tasks", "", w.token)
	if res.Code == http.StatusNoContent {
		return "", 0, 0
	}
	var payload struct {
		ID           int64  `json:"id"`
		DeploymentID int64  `json:"deployment_id"`
		Type         string `json:"type"`
		Action       string `json:"action"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &payload); err != nil || res.Code != http.StatusOK {
		w.t.Fatalf("poll: %d %s", res.Code, res.Body)
	}
	if payload.Action != "" {
		payload.Type = payload.Action
	}
	return payload.Type, payload.ID, payload.DeploymentID
}

func (w *worker) expect(kind string, deployment int64) int64 {
	w.t.Helper()
	gotKind, task, gotDeployment := w.poll()
	if gotKind != kind || gotDeployment != deployment {
		w.t.Fatalf("got task %q of deployment %d, want %q of %d", gotKind, gotDeployment, kind, deployment)
	}
	return task
}

func (w *worker) complete(task int64, status string) int {
	return doJSON(w.handler, http.MethodPost, fmt.Sprintf("/api/v1/tasks/%d/complete", task), fmt.Sprintf(`{"status":%q,"message":"m"}`, status), w.token).Code
}

func (w *worker) do(kind string, deployment int64, status string) {
	w.t.Helper()
	if code := w.complete(w.expect(kind, deployment), status); code != http.StatusOK {
		w.t.Fatalf("complete %s: %d", kind, code)
	}
}

func (w *worker) deploy() int64 {
	w.t.Helper()
	id := w.push()
	w.do("build", id, "succeeded")
	w.do("run", id, "succeeded")
	w.status(id, "running")
	return id
}

func (w *worker) cancel(id int64) int {
	return doJSON(w.handler, http.MethodDelete, fmt.Sprintf("/api/v1/deployments/%d", id), "", "admin-token").Code
}

func (w *worker) status(id int64, want string) {
	w.t.Helper()
	assertDeploymentStatus(w.t, w.st, id, want)
}

// later runs the parts of the control loop that depend on the time as if it were that much later.
func (w *worker) later(wait time.Duration) {
	w.t.Helper()
	now := time.Now().Add(wait)
	if err := w.srv.retryDueFailedDeployments(context.Background(), now); err != nil {
		w.t.Fatal(err)
	}
	if err := w.srv.sweepStaleWork(context.Background(), now); err != nil {
		w.t.Fatal(err)
	}
	w.schedule()
}

func (w *worker) idle() {
	w.t.Helper()
	if kind, _, id := w.poll(); kind != "" {
		w.t.Fatalf("unexpected task %q of deployment %d", kind, id)
	}
}

// Finding 6.
func TestCancelStopsWhateverWasStarted(t *testing.T) {
	t.Parallel()
	t.Run("pending", func(t *testing.T) {
		t.Parallel()
		w := newWorker(t, "")
		w.srv.cfg.MaxScheduleBatch = 0
		id := w.push()
		if w.srv.cfg.MaxScheduleBatch = 10; w.cancel(id) != http.StatusOK {
			t.Fatal("a deployment without an agent must stop at once")
		}
		w.status(id, "stopped")
		w.later(24 * time.Hour)
		w.idle()
	})
	t.Run("building", func(t *testing.T) {
		t.Parallel()
		w := newWorker(t, "")
		id := w.push()
		build := w.expect("build", id)
		if code := w.cancel(id); code != http.StatusAccepted {
			t.Fatalf("cancel: %d", code)
		}
		if code := w.complete(build, "succeeded"); code != http.StatusOK {
			t.Fatalf("late result: %d", code)
		}
		w.do("stop", id, "succeeded")
		w.status(id, "stopped")
		w.idle()
	})
	t.Run("deploying", func(t *testing.T) {
		t.Parallel()
		w := newWorker(t, "")
		id := w.push()
		w.do("build", id, "succeeded")
		run := w.expect("run", id)
		w.cancel(id)
		w.complete(run, "succeeded")
		w.status(id, "stopping")
		w.do("stop", id, "succeeded")
		w.status(id, "stopped")
	})
	t.Run("waiting for a retry", func(t *testing.T) {
		t.Parallel()
		w := newWorker(t, "")
		id := w.push()
		w.do("build", id, "failed")
		w.do("stop", id, "succeeded")
		w.cancel(id)
		w.status(id, "stopped")
		w.later(24 * time.Hour)
		w.idle()
	})
}

func TestRetryWaitsForTheStop(t *testing.T) {
	t.Parallel()
	w := newWorker(t, "")
	id := w.deploy()
	if _, err := w.st.FailDeployment(context.Background(), id, "running", "x", true); err != nil {
		t.Fatal(err)
	}
	w.later(time.Hour)
	w.status(id, "failed")
	if res := doJSON(w.handler, http.MethodPost, fmt.Sprintf("/api/v1/deployments/%d/retry", id), "", "admin-token"); res.Code != http.StatusConflict {
		t.Fatalf("manual retry before the stop: %d", res.Code)
	}
	w.do("stop", id, "failed")
	w.idle()
	w.later(time.Hour) // The failed stop is tried again.
	w.do("stop", id, "succeeded")
	w.later(time.Hour)
	w.do("build", id, "succeeded")
}

// Finding 12.
func TestStoppedAppStaysStopped(t *testing.T) {
	t.Parallel()
	w := newWorker(t, "")
	w.srv.cfg.TaskLeaseTimeout = 15 * time.Minute
	id := w.deploy()
	w.cancel(id)
	w.expect("stop", id)
	w.later(time.Hour) // The lease of the stop expires.
	w.status(id, "stopping")
	if changed, err := w.st.FailDeployment(context.Background(), id, "running", "a probe that started before the stop", true); err != nil || len(changed) != 0 {
		t.Fatalf("a late probe changed the deployment: %v %v", changed, err)
	}
	w.do("stop", id, "succeeded")
	w.status(id, "stopped")
	w.later(24 * time.Hour)
	w.status(id, "stopped")
	w.idle()
}

// Finding 14.
func TestAgentRestartFreesItsWorkAtOnce(t *testing.T) {
	t.Parallel()
	w := newWorker(t, "")
	id := w.push()
	w.expect("build", id)
	w.register()
	stop := w.expect("stop", id)
	w.status(id, "failed")
	w.register()
	if again := w.expect("stop", id); again != stop {
		t.Fatalf("the stop was not repeated: %d, %d", stop, again)
	}
	w.complete(stop, "succeeded")
	w.later(time.Hour)
	w.do("build", id, "succeeded")
	w.do("run", id, "succeeded")
	w.status(id, "running")
}

func TestQueuedWorkExpiresOnlyWithItsAgent(t *testing.T) {
	t.Parallel()
	w := newWorker(t, "")
	w.srv.cfg.TaskLeaseTimeout = 40 * time.Millisecond
	building := w.push()
	time.Sleep(60 * time.Millisecond)
	if known, err := w.st.UpdateAgentHeartbeat(context.Background(), "worker-1", 0, 0); err != nil || !known {
		t.Fatal(known, err)
	}
	if err := w.srv.sweepStaleWork(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	w.status(building, "building")
	time.Sleep(60 * time.Millisecond)
	if err := w.srv.sweepStaleWork(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	w.status(building, "failed")

	pending := createDeploymentForStateTest(t, w.st, store.Deployment{AppName: "other", Status: "pending", ConfigJSON: "{}", Host: "other.nforge.space"})
	if err := w.srv.sweepStaleWork(context.Background(), time.Now().Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	w.status(pending.ID, "pending")
}

func TestRemovedAgentDoesNotBlockAStop(t *testing.T) {
	t.Parallel()
	w := newWorker(t, "")
	id := w.deploy()
	w.cancel(id)
	w.srv.cfg.Agents = w.srv.cfg.Agents[1:]
	if err := w.srv.sweepStaleWork(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	w.status(id, "stopped")
}

// Finding 15.
func TestNewerDeploymentReplacesOlderOnes(t *testing.T) {
	t.Parallel()
	w := newWorker(t, "")
	running := w.deploy()
	older := w.push()
	build := w.expect("build", older)
	newer := w.push()
	w.status(running, "running")
	w.status(older, "stopping")
	w.complete(build, "succeeded")
	w.do("stop", older, "succeeded")
	w.do("build", newer, "succeeded")
	w.do("run", newer, "succeeded")
	w.status(newer, "running")
	w.status(older, "stopped")
	w.do("stop", running, "succeeded")
	if res := doJSON(w.handler, http.MethodPost, fmt.Sprintf("/api/v1/deployments/%d/retry", older), "", "admin-token"); res.Code != http.StatusConflict {
		t.Fatalf("an old deployment could be retried over a newer one: %d", res.Code)
	}
}

// Findings 22 and 23.
func TestCancelDuringBuildCompletionNeverStartsTheApp(t *testing.T) {
	t.Parallel()
	w := newWorker(t, "")
	for range 40 {
		id := w.push()
		build := w.expect("build", id)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); w.complete(build, "succeeded") }()
		go func() { defer wg.Done(); w.cancel(id) }()
		wg.Wait()
		w.do("stop", id, "succeeded")
		w.status(id, "stopped")
		w.idle()
	}
}

func TestResultIsStoredWholeOrNotAtAll(t *testing.T) {
	t.Parallel()
	w := newWorker(t, "")
	id := w.push()
	build := w.expect("build", id)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	task, _, err := w.st.GetTask(context.Background(), build)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.srv.finishTask(ctx, w.srv.cfg.Agents[0], task, store.Outcome{Succeeded: true}); err == nil {
		t.Fatal("expected an error")
	}
	w.status(id, "building")
	if code := w.complete(build, "succeeded"); code != http.StatusOK {
		t.Fatalf("second report: %d", code)
	}
	w.do("run", id, "succeeded")
	w.status(id, "running")
}

// Finding 38, and the app must survive a Caddy outage.
func TestRouteFailureKeepsBothVersions(t *testing.T) {
	t.Parallel()
	caddy := newCaddyAdminMock(t, false)
	w := newWorker(t, caddy.URL())
	first := w.deploy()
	caddy.mu.Lock()
	caddy.failLoad = true
	caddy.mu.Unlock()
	second := w.deploy()
	w.status(first, "running")
	if !w.srv.needsRecheck() {
		t.Fatal("the route failure was forgotten")
	}
	if _, ok, _ := w.st.DeploymentRetryStateByDeploymentID(context.Background(), second); ok {
		t.Fatal("a route failure used up a retry")
	}
	caddy.mu.Lock()
	caddy.failLoad = false
	caddy.mu.Unlock()
	if err := w.srv.syncRoutes(context.Background()); err != nil {
		t.Fatal(err)
	}
	w.status(first, "stopping")
	w.status(second, "running")
}

func TestAutomaticRetriesAreLimited(t *testing.T) {
	t.Parallel()
	w := newWorker(t, "")
	id := w.push()
	builds := 0
	for range 30 {
		if kind, task, _ := w.poll(); kind != "" {
			if w.complete(task, map[string]string{"build": "failed", "stop": "succeeded"}[kind]); kind == "build" {
				builds++
			}
			continue
		}
		w.later(time.Hour)
	}
	if w.status(id, "failed"); builds != 1+maxRetryAttempts {
		t.Fatalf("%d builds, want 1 and %d retries", builds, maxRetryAttempts)
	}
}

// Finding 7.
func TestLostRoutesAreRestored(t *testing.T) {
	t.Parallel()
	caddy := newCaddyAdminMock(t, false)
	w := newWorker(t, caddy.URL())
	w.deploy()
	caddy.mu.Lock()
	caddy.config = []byte(`{"apps":{"http":{"servers":{"srv0":{"listen":[":443"],"routes":[{"handle":[{"handler":"static_response"}]},{"@id":"forge-gone","match":[{"host":["gone"]}]}]}}}}}`)
	caddy.mu.Unlock()
	loads := atomic.LoadInt32(&caddy.loadCalls)
	for range 2 {
		if err := w.srv.syncRoutes(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if got := atomic.LoadInt32(&caddy.loadCalls) - loads; got != 1 {
		t.Fatalf("%d loads, want one repair and then nothing", got)
	}
	if caddyRouteDial(t, caddy.LastLoadBody(), "app") == "" {
		t.Fatal("the route is missing")
	}
	if body := string(caddy.LastLoadBody()); !strings.Contains(body, "static_response") || !strings.Contains(body, ":443") || strings.Contains(body, "forge-gone") {
		t.Fatalf("foreign routes were changed or an old one was kept: %s", body)
	}
}

// Finding 36.
func TestHealthProbeDoesNotFollowRedirects(t *testing.T) {
	t.Parallel()
	var reached atomic.Bool
	inner := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Store(true) }))
	defer inner.Close()
	app := httptest.NewServer(http.RedirectHandler(inner.URL, http.StatusFound))
	defer app.Close()
	host, port, err := splitTestServerAddress(app.URL)
	if err != nil {
		t.Fatal(err)
	}
	w := newWorker(t, "")
	d := createDeploymentForStateTest(t, w.st, store.Deployment{AppName: "app", Status: "running", ConfigJSON: testForgeConfigJSON(t, "app"), AssignedAgentID: "worker-1", Host: "app.nforge.space", TargetPort: port})
	w.srv.cfg.Agents[0].Address = host
	if result, err := w.srv.probeDeployment(context.Background(), d); err != nil || !result.healthy || reached.Load() {
		t.Fatalf("result %+v, error %v, redirect followed: %v", result, err, reached.Load())
	}
}

// Finding 23.
func TestRunFinishesOpenRequestsBeforeItReturns(t *testing.T) {
	t.Parallel()
	w := newWorker(t, "")
	w.srv.cfg.Addr = fmt.Sprintf("127.0.0.1:%d", unusedLocalPort(t))
	w.srv.cfg.WorkDir = t.TempDir()
	w.srv.cfg.SchedulerTick = 10 * time.Millisecond
	w.srv.cfg.TaskPollTimeout = 25 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.srv.Run(ctx) }()
	status := make(chan int, 1)
	go func() {
		for {
			req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+w.srv.cfg.Addr+"/api/v1/agents/worker-1/tasks", nil)
			req.Header.Set("Authorization", "Bearer agent-token")
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				time.Sleep(10 * time.Millisecond)
				continue
			}
			_ = res.Body.Close()
			status <- res.StatusCode
			return
		}
	}()
	time.Sleep(300 * time.Millisecond)
	start := time.Now()
	cancel()
	if code := <-status; code != http.StatusNoContent {
		t.Fatalf("the open poll got %d", code)
	}
	if err := <-done; err != nil || time.Since(start) > 3*time.Second {
		t.Fatalf("Run returned %v after %s", err, time.Since(start))
	}
}

// Findings 32 and 33.
func TestMetricsShowFailuresAndHealth(t *testing.T) {
	t.Parallel()
	w := newWorker(t, "")
	w.srv.cfg.BackupDir = t.TempDir()
	expect := func(when string, lines ...string) {
		t.Helper()
		body := doJSON(w.handler, http.MethodGet, "/metrics", "", "admin-token").Body.String()
		for _, line := range lines {
			if !strings.Contains(body, line+"\n") {
				t.Fatalf("%s: %q is missing in\n%s", when, line, body)
			}
		}
	}
	id := w.push()
	expect("before", "forge_deployment_failures_total 0", `forge_apps{state="down"} 0`, "forge_last_backup_timestamp_seconds 0")
	w.do("build", id, "failed")
	expect("after a failure", "forge_deployment_failures_total 1", `forge_apps{state="down"} 1`)
	w.do("stop", id, "succeeded")
	w.later(time.Hour)
	w.do("build", id, "succeeded")
	w.do("run", id, "succeeded")
	expect("after the retry", "forge_deployment_failures_total 1", `forge_apps{state="down"} 0`, `forge_apps{state="healthy"} 1`, "forge_routes_in_sync 1")
	if err := w.st.SetDeploymentHealthObservation(context.Background(), id, "unhealthy", "x"); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(w.srv.cfg.BackupDir, "forge-1.db.gz")
	if err := os.WriteFile(backup, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(backup, time.Unix(1234, 0), time.Unix(1234, 0)); err != nil {
		t.Fatal(err)
	}
	expect("while unhealthy", `forge_apps{state="unhealthy"} 1`, "forge_last_backup_timestamp_seconds 1234")
}

// crash fails a running app as three failed probes would.
func (w *worker) crash(id int64) {
	w.t.Helper()
	if _, err := w.st.FailDeployment(context.Background(), id, "running", "crashed", true); err != nil {
		w.t.Fatal(err)
	}
	w.status(id, "failed")
	w.do("stop", id, "succeeded")
}

func TestLiveVersionIsRestartedWhenNewerOnesFail(t *testing.T) {
	t.Parallel()
	for _, end := range []string{"failed", "cancelled", "still building"} {
		t.Run(end, func(t *testing.T) {
			t.Parallel()
			w := newWorker(t, "")
			live := w.deploy()
			newer := w.push()
			build := w.expect("build", newer)
			if end == "cancelled" {
				w.cancel(newer)
			}
			if end != "still building" {
				w.complete(build, "failed")
				w.do("stop", newer, "succeeded")
			}
			w.crash(live)
			w.later(time.Hour)
			d, _, _ := w.st.GetDeployment(context.Background(), live)
			if d.Status != "building" {
				t.Fatalf("the live version is %q", d.Status)
			}
		})
	}
	t.Run("not once a newer one has served", func(t *testing.T) {
		t.Parallel()
		w := newWorker(t, "")
		old := w.deploy()
		w.crash(old)
		w.deploy()
		w.later(time.Hour)
		w.status(old, "failed")
		w.idle()
	})
}

func TestAppThatKeepsCrashingIsGivenUp(t *testing.T) {
	t.Parallel()
	w := newWorker(t, "")
	id := w.deploy()
	for range maxRetryAttempts {
		w.crash(id)
		w.later(time.Hour)
		w.do("build", id, "succeeded")
		w.do("run", id, "succeeded")
	}
	// Too early to call it stable.
	if err := w.st.ForgetFailures(context.Background(), id, time.Now().Add(-stableAfter)); err != nil {
		t.Fatal(err)
	}
	w.crash(id)
	w.later(24 * time.Hour)
	w.status(id, "failed")
	w.idle()

	stable := newWorker(t, "")
	id = stable.deploy()
	stable.crash(id)
	stable.later(time.Hour)
	stable.do("build", id, "succeeded")
	stable.do("run", id, "succeeded")
	if err := stable.st.ForgetFailures(context.Background(), id, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := stable.st.DeploymentRetryStateByDeploymentID(context.Background(), id); ok || err != nil {
		t.Fatalf("failures are still counted, error %v", err)
	}
}

func TestAppsOfARemovedWorkerMoveToAnother(t *testing.T) {
	t.Parallel()
	w := newWorker(t, "")
	id := w.deploy()
	w.srv.cfg.Agents = w.srv.cfg.Agents[1:]
	w.id, w.token = "worker-2", "other-agent-token"
	w.register()
	w.later(0)
	w.status(id, "failed")
	w.later(time.Hour)
	w.do("build", id, "succeeded")
	w.do("run", id, "succeeded")
	w.status(id, "running")
}

func TestProbesUseTheTimeoutOfTheManifestAndDoNotAddUp(t *testing.T) {
	t.Parallel()
	w := newWorker(t, "")
	app := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) { time.Sleep(2500 * time.Millisecond) }))
	defer app.Close()
	host, port, _ := net.SplitHostPort(app.Listener.Addr().String())
	w.srv.cfg.Agents[0].Address = host
	target, _ := strconv.Atoi(port)
	deployments := make([]store.Deployment, 4)
	for i := range deployments {
		deployments[i] = store.Deployment{ID: int64(i + 1), AssignedAgentID: "worker-1", TargetPort: target, ConfigJSON: `{"health":{"path":"/","timeout":"5s"}}`}
	}
	started := time.Now()
	for _, probe := range w.srv.probeAll(context.Background(), deployments) {
		if !probe.result.healthy || probe.err != nil {
			t.Fatalf("%+v", probe)
		}
	}
	if elapsed := time.Since(started); elapsed > 7*time.Second {
		t.Fatalf("four probes took %s", elapsed)
	}
}
