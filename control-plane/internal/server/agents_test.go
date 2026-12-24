package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"forge/control-plane/internal/config"
	"forge/control-plane/internal/forgeyaml"
	"forge/control-plane/internal/store"
)

func testAgent(id string, token string) config.Agent {
	return config.Agent{ID: id, TokenSHA256: config.HashAgentToken(token), Address: "127.0.0.1", CPUCapacity: 2, MemoryCapacity: 1 << 30}
}

func registerBody(id string) string {
	return `{"id":"` + id + `","hostname":"h","cpu_capacity":9999,"memory_capacity":99999999999999,"cpu_used":-500,"memory_used":-500}`
}

// claimableTask stores a deployment and a pending task for worker-1.
func claimableTask(t *testing.T, st *store.Store, taskType string, payload string) store.Task {
	t.Helper()
	ctx := context.Background()
	if err := st.UpsertAgent(ctx, store.Agent{ID: "worker-1", Hostname: "worker-1", Address: "127.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	status := map[string]string{"build": "building", "run": "deploying"}[taskType]
	deployment := createDeploymentForStateTest(t, st, store.Deployment{
		AppName: "app", RepoURL: "https://github.com/example/private.git", CommitSHA: strings.Repeat("1", 40), Branch: "main",
		Status: status, ConfigJSON: testForgeConfigJSON(t, "app"), AssignedAgentID: "worker-1", Host: "app.nforge.space", TargetPort: 21003,
	})
	task, err := st.CreateTask(ctx, store.Task{DeploymentID: deployment.ID, AgentID: "worker-1", Type: taskType, Status: "pending", PayloadJSON: payload})
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func setTestSecret(t *testing.T, srv *Server, st *store.Store, aad string) {
	t.Helper()
	nonce, ciphertext, err := srv.vault.Encrypt("FAKE-secret-value", aad)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ClaimApp(context.Background(), "app", "example/private"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSecret(context.Background(), store.Secret{AppName: "app", Key: "API_KEY", Nonce: nonce, Ciphertext: ciphertext}); err != nil {
		t.Fatal(err)
	}
}

func TestAgentCannotActAsAnother(t *testing.T) {
	_, handler, st := newRepoCredentialTestServer(t)
	task := claimableTask(t, st, "build", `{}`)
	tests := []struct {
		method, path, body string
		want               int
	}{
		{http.MethodPost, "/api/v1/agents/register", registerBody("worker-1"), http.StatusForbidden},
		{http.MethodPost, "/api/v1/agents/worker-1/heartbeat", `{"cpu_used":0,"memory_used":0}`, http.StatusForbidden},
		{http.MethodGet, "/api/v1/agents/worker-1/tasks", "", http.StatusForbidden},
		{http.MethodPost, fmt.Sprintf("/api/v1/agents/worker-1/tasks/%d/repo-credential", task.ID), "", http.StatusForbidden},
		{http.MethodPost, fmt.Sprintf("/api/v1/agents/worker-2/tasks/%d/repo-credential", task.ID), "", http.StatusForbidden},
		{http.MethodPost, fmt.Sprintf("/api/v1/tasks/%d/events", task.ID), `{"level":"info","message":"x"}`, http.StatusNotFound},
		{http.MethodPost, fmt.Sprintf("/api/v1/tasks/%d/complete", task.ID), `{"status":"succeeded"}`, http.StatusNotFound},
	}
	for _, test := range tests {
		if res := doJSON(handler, test.method, test.path, test.body, "other-agent-token"); res.Code != test.want {
			t.Errorf("%s %s: got %d, want %d", test.method, test.path, res.Code, test.want)
		}
		for _, token := range []string{"", "wrong", "admin-token"} {
			if res := doJSON(handler, test.method, test.path, test.body, token); res.Code != http.StatusUnauthorized {
				t.Errorf("%s %s with token %q: got %d", test.method, test.path, token, res.Code)
			}
		}
	}
	after, _, err := st.GetTask(context.Background(), task.ID)
	if err != nil || after.Status != "pending" {
		t.Fatalf("the task changed to %q (%v)", after.Status, err)
	}
}

func TestAgentCannotChooseItsAddressOrCapacity(t *testing.T) {
	srv, handler, st := newRepoCredentialTestServer(t)
	srv.cfg.Agents[0].Address = "10.0.0.5"
	if res := doJSON(handler, http.MethodPost, "/api/v1/agents/register", strings.Replace(registerBody("worker-1"), `"hostname"`, `"address":"6.6.6.6","hostname"`, 1), "agent-token"); res.Code != http.StatusBadRequest {
		t.Fatalf("an address was accepted: %d", res.Code)
	}
	if res := doJSON(handler, http.MethodPost, "/api/v1/agents/register", registerBody("worker-1"), "agent-token"); res.Code != http.StatusOK {
		t.Fatalf("register: %d %s", res.Code, res.Body)
	}
	if res := doJSON(handler, http.MethodPost, "/api/v1/agents/worker-1/heartbeat", `{"cpu_used":-9,"memory_used":-9}`, "agent-token"); res.Code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", res.Code, res.Body)
	}
	agent, ok, err := st.GetAgent(context.Background(), "worker-1")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if agent.Address != "10.0.0.5" || agent.CPUCapacity != 2 || agent.MemoryCapacity != 1<<30 || agent.CPUUsed != 0 || agent.MemoryUsed != 0 {
		t.Fatalf("unexpected agent %+v", agent)
	}
}

func TestReportedPortIsIgnored(t *testing.T) {
	_, handler, st := newRepoCredentialTestServer(t)
	task := claimableTask(t, st, "run", `{}`)
	res := doJSON(handler, http.MethodPost, fmt.Sprintf("/api/v1/tasks/%d/complete", task.ID), `{"status":"succeeded","port":2019}`, "agent-token")
	if res.Code != http.StatusOK {
		t.Fatalf("complete: %d %s", res.Code, res.Body)
	}
	deployment, _, err := st.GetDeployment(context.Background(), task.DeploymentID)
	if err != nil || deployment.Status != "running" || deployment.TargetPort != 21003 {
		t.Fatalf("unexpected deployment %+v (%v)", deployment, err)
	}
}

func TestSecretsAreDecryptedOnlyForTasksThatStartAnApp(t *testing.T) {
	tests := map[string]struct {
		taskType, payload string
		want              string
	}{
		"run":   {"run", `{"app_name":"app","env_keys":["API_KEY","UNSET"]}`, "FAKE-secret-value"},
		"build": {"build", `{"app_name":"app","env_keys":["API_KEY"]}`, ""},
		"stop":  {"run", `{"action":"stop","app_name":"app","env_keys":["API_KEY"]}`, ""},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			srv, handler, st := newRepoCredentialTestServer(t)
			setTestSecret(t, srv, st, "app:API_KEY")
			claimableTask(t, st, test.taskType, test.payload)
			res := doJSON(handler, http.MethodGet, "/api/v1/agents/worker-1/tasks", "", "agent-token")
			var payload struct {
				Env map[string]string `json:"env"`
			}
			if err := json.Unmarshal(res.Body.Bytes(), &payload); err != nil || res.Code != http.StatusOK {
				t.Fatalf("claim: %d %s", res.Code, res.Body)
			}
			if payload.Env == nil || payload.Env["API_KEY"] != test.want {
				t.Fatalf("unexpected env %v", payload.Env)
			}
			if _, ok := payload.Env["UNSET"]; ok {
				t.Fatal("a secret without a value was sent")
			}
		})
	}
}

func TestUnreadableSecretFailsTheDeployment(t *testing.T) {
	srv, handler, st := newRepoCredentialTestServer(t)
	setTestSecret(t, srv, st, "another-app:API_KEY")
	task := claimableTask(t, st, "run", `{"app_name":"app","env_keys":["API_KEY"]}`)
	if res := doJSON(handler, http.MethodGet, "/api/v1/agents/worker-1/tasks", "", "agent-token"); !strings.Contains(res.Body.String(), `"action":"stop"`) {
		t.Fatalf("got %d %s, want the stop that follows the failure", res.Code, res.Body)
	}
	assertDeploymentStatus(t, st, task.DeploymentID, "failed")
}

func TestStoredPayloadHoldsSecretNamesOnly(t *testing.T) {
	srv, _, st := newRepoCredentialTestServer(t)
	setTestSecret(t, srv, st, "app:API_KEY")
	appConfig := forgeyaml.Config{Name: "app", Env: []string{"API_KEY"}}
	payload, err := srv.taskPayload(context.Background(), store.Deployment{ID: 1, AppName: "app"}, appConfig)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(payload)
	if strings.Contains(string(data), "FAKE-secret-value") || !strings.Contains(string(data), `"env_keys":["API_KEY"]`) {
		t.Fatalf("unexpected payload %s", data)
	}
}

func TestSchedulingUsesOnlyEnrolledAndPermittedAgents(t *testing.T) {
	ctx := context.Background()
	schedule := func(app string, adminApp bool) string {
		srv, _, st := newRepoCredentialTestServer(t)
		srv.cfg.OnlineWindow = time.Hour
		srv.cfg.MaxScheduleBatch = 10
		srv.cfg.Agents[1].AdminApp = adminApp
		for _, id := range []string{"worker-1", "worker-2", "removed"} {
			if err := st.UpsertAgent(ctx, store.Agent{ID: id, Hostname: id, CPUCapacity: 99, MemoryCapacity: 1 << 40}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := st.UpdateAgentHeartbeat(ctx, "worker-2", 1, 0); err != nil {
			t.Fatal(err)
		}
		if err := st.ClaimApp(ctx, app, "example/admin"); err != nil {
			t.Fatal(err)
		}
		deployment := createDeploymentForStateTest(t, st, store.Deployment{AppName: app, RepoURL: "https://github.com/example/admin.git", CommitSHA: strings.Repeat("1", 40), Branch: "main", Status: "pending", ConfigJSON: testForgeConfigJSON(t, app), Host: app + ".nforge.space"})
		if err := srv.schedulePending(ctx); err != nil {
			t.Fatal(err)
		}
		deployment, _, err := st.GetDeployment(ctx, deployment.ID)
		if err != nil {
			t.Fatal(err)
		}
		return deployment.AssignedAgentID
	}
	if got := schedule("app", false); got != "worker-1" {
		t.Errorf("app went to %q", got)
	}
	if got := schedule("admin", true); got != "worker-2" {
		t.Errorf("admin app went to %q", got)
	}
	if got := schedule("admin", false); got != "" {
		t.Errorf("admin app went to %q without permission", got)
	}
}

func TestRemovedAgentIsNotUsed(t *testing.T) {
	ctx := context.Background()
	srv, _, st := newRepoCredentialTestServer(t)
	removed := store.Agent{ID: "removed", Hostname: "removed", Address: "10.0.0.9", CPUCapacity: 1, MemoryCapacity: 1}
	if err := st.UpsertAgent(ctx, removed); err != nil {
		t.Fatal(err)
	}
	if got := srv.eligibleAgents([]store.Agent{removed}, "app"); len(got) != 0 {
		t.Fatalf("a removed agent may still get work: %+v", got)
	}
	if _, ok, err := srv.enrolledAgent(ctx, "removed"); ok || err != nil {
		t.Fatalf("a removed agent still counts as a route target (%v)", err)
	}
}

func TestHeartbeatRenewsOnlyTheAgentsOwnLease(t *testing.T) {
	ctx := context.Background()
	srv, handler, st := newRepoCredentialTestServer(t)
	srv.cfg.TaskLeaseTimeout = 30 * time.Millisecond
	task := claimableTask(t, st, "build", `{}`)
	if err := st.UpsertAgent(ctx, store.Agent{ID: "worker-2", Hostname: "worker-2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ClaimNextTask(ctx, "worker-1"); err != nil {
		t.Fatal(err)
	}
	beat := func(agent string, token string) {
		time.Sleep(40 * time.Millisecond)
		body := fmt.Sprintf(`{"cpu_used":0,"memory_used":0,"task_id":%d}`, task.ID)
		if res := doJSON(handler, http.MethodPost, "/api/v1/agents/"+agent+"/heartbeat", body, token); res.Code != http.StatusOK {
			t.Fatalf("heartbeat: %d %s", res.Code, res.Body)
		}
		if err := srv.sweepStaleWork(ctx, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	beat("worker-1", "agent-token")
	assertDeploymentStatus(t, st, task.DeploymentID, "building")
	beat("worker-2", "other-agent-token")
	assertDeploymentStatus(t, st, task.DeploymentID, "failed")
}

func TestHeartbeatOfAnUnregisteredAgent(t *testing.T) {
	_, handler, _ := newRepoCredentialTestServer(t)
	if res := doJSON(handler, http.MethodPost, "/api/v1/agents/worker-1/heartbeat", `{"cpu_used":0,"memory_used":0}`, "agent-token"); res.Code != http.StatusNotFound {
		t.Fatalf("got %d, want 404 so that the agent registers", res.Code)
	}
}

func TestSecretLimits(t *testing.T) {
	srv, handler, st := newRepoCredentialTestServer(t)
	setTestSecret(t, srv, st, "app:API_KEY")
	put := func(key string, value string) int {
		body, _ := json.Marshal(map[string]string{"value": value})
		return doJSON(handler, http.MethodPut, "/api/v1/apps/app/secrets/"+key, string(body), "admin-token").Code
	}
	for key, value := range map[string]string{"BIG": strings.Repeat("a", maxSecretBytes), "ZERO": "a\x00b", "PORT": "1", "1A": "x", "A-B": "x"} {
		if code := put(key, value); code != http.StatusBadRequest {
			t.Errorf("secret %s was accepted: %d", key, code)
		}
	}
	for _, key := range []string{"A", "B", "C"} {
		if code := put(key, strings.Repeat("a", maxSecretBytes-10)); code != http.StatusOK {
			t.Fatalf("secret %s: %d", key, code)
		}
	}
	task := claimableTask(t, st, "run", `{"app_name":"app","env_keys":["A","B","C"]}`)
	if res := doJSON(handler, http.MethodGet, "/api/v1/agents/worker-1/tasks", "", "agent-token"); !strings.Contains(res.Body.String(), `"action":"stop"`) {
		t.Fatalf("got %d, want the stop that follows the failure", res.Code)
	}
	assertDeploymentStatus(t, st, task.DeploymentID, "failed")
}

func TestResponsesCarryTheirLength(t *testing.T) {
	_, handler, st := newRepoCredentialTestServer(t)
	claimableTask(t, st, "build", `{"app_name":"`+strings.Repeat("a", 5000)+`"}`)
	res := doJSON(handler, http.MethodGet, "/api/v1/agents/worker-1/tasks", "", "agent-token")
	if got := res.Header().Get("Content-Length"); res.Code != http.StatusOK || got != fmt.Sprint(res.Body.Len()) {
		t.Fatalf("status %d, length %q for %d bytes", res.Code, got, res.Body.Len())
	}
}
