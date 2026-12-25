package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"forge/control-plane/internal/vault"
)

const githubToken = "FAKE-github-token-0123456789"

// fakeGitHub records the states it is told and answers with code.
type fakeGitHub struct {
	code   int
	states []string
	last   map[string]string
}

func newGitHub(t *testing.T, w *worker) *fakeGitHub {
	t.Helper()
	github := &fakeGitHub{code: http.StatusCreated}
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/repos/example/app/statuses/"+strings.Repeat("1", 40) || r.Header.Get("Authorization") != "Bearer "+githubToken {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		github.last = nil
		if err := json.NewDecoder(r.Body).Decode(&github.last); err != nil {
			t.Error(err)
		}
		github.states = append(github.states, github.last["state"])
		rw.WriteHeader(github.code)
	}))
	t.Cleanup(server.Close)
	w.srv.cfg.GitHubAPIURL = server.URL
	return github
}

func (w *worker) report(after time.Duration) {
	w.t.Helper()
	if err := w.srv.reportCommitStatuses(w.t.Context(), time.Now().Add(after)); err != nil {
		w.t.Fatal(err)
	}
}

func (w *worker) credential() {
	w.t.Helper()
	var err error
	if w.srv.vault, err = vault.New(make([]byte, 32)); err != nil {
		w.t.Fatal(err)
	}
	w.srv.cfg.AllowedRepos = []string{"example/app"}
	if res := doJSON(w.handler, http.MethodPut, "/api/v1/repos/example/app/credential", `{"token":"`+githubToken+`"}`, "admin-token"); res.Code != http.StatusOK {
		w.t.Fatalf("credential: %d %s", res.Code, res.Body)
	}
}

func (g *fakeGitHub) expect(t *testing.T, states ...string) {
	t.Helper()
	if strings.Join(g.states, " ") != strings.Join(states, " ") {
		t.Fatalf("GitHub was told %v, want %v", g.states, states)
	}
}

func TestCommitStatusFollowsTheDeployment(t *testing.T) {
	t.Parallel()
	w := newWorker(t, "")
	github := newGitHub(t, w)
	w.credential()
	first := w.push()
	w.report(0)
	w.report(0)
	github.expect(t, "pending")
	w.do("build", first, "succeeded")
	w.report(0)
	w.do("run", first, "succeeded")
	w.report(0)
	github.expect(t, "pending", "success")
	if github.last["context"] != "forge/app" || github.last["target_url"] != "https://app.nforge.space" {
		t.Fatalf("%v", github.last)
	}
	w.cancel(first)
	w.report(0)
	github.expect(t, "pending", "success")
}

func TestCommitStatusOfFailedAndCancelledDeployments(t *testing.T) {
	t.Parallel()
	w := newWorker(t, "")
	github := newGitHub(t, w)
	w.credential()
	first := w.push()
	w.report(0)
	if code := doJSON(w.handler, http.MethodPost, fmt.Sprintf("/api/v1/tasks/%d/complete", w.expect("build", first)), `{"status":"failed","message":"FAKE output of the app"}`, w.token).Code; code != http.StatusOK {
		t.Fatal(code)
	}
	w.report(0)
	github.expect(t, "pending", "failure")
	if strings.Contains(github.last["description"], "output") {
		t.Fatalf("the output was published: %v", github.last)
	}
	second := w.push()
	w.report(0)
	w.cancel(second)
	w.report(0)
	github.expect(t, "pending", "failure", "pending", "error")
}

func TestCommitStatusErrorsAreRetriedLater(t *testing.T) {
	t.Parallel()
	w := newWorker(t, "")
	github := newGitHub(t, w)
	id := w.push()
	w.report(0) // There is no credential, so nothing is sent.
	github.expect(t)
	w.credential()
	github.code = http.StatusForbidden
	w.report(time.Minute)
	w.report(0)
	github.expect(t, "pending")
	github.code = http.StatusCreated
	w.do("build", id, "succeeded")
	w.do("run", id, "succeeded")
	w.report(5 * time.Minute)
	github.expect(t, "pending", "success")
}

func TestOldDeploymentsAreNotReported(t *testing.T) {
	t.Parallel()
	w := newWorker(t, "")
	github := newGitHub(t, w)
	w.credential()
	w.deploy()
	w.report(2 * commitStatusWindow)
	github.expect(t)
}
