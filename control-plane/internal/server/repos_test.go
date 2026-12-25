package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"forge/control-plane/internal/store"
)

func pushEvent(t *testing.T, handler http.Handler, repo string, commit string, secret string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]interface{}{"ref": "refs/heads/main", "after": commit, "repository": map[string]string{"full_name": repo}})
	if err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/webhook/github", strings.NewReader(string(body)))
	req.Header.Set("X-GitHub-Event", "push")
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	return res
}

func deploymentCount(t *testing.T, st *store.Store) int {
	t.Helper()
	deployments, err := st.ListDeployments(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	return len(deployments)
}

func TestWebhookSecretBelongsToOneRepository(t *testing.T) {
	srv, handler, st := newManualDeployTestServer(t)
	srv.cfg.WebhookSecret = "FAKE-root-secret"
	repo := newLocalForgeRepo(t, "app", "main")
	configureGitInsteadOf(t, "https://github.com/example/app.git", repo)
	head := gitOutput(t, repo, "rev-parse", "HEAD")

	res := doJSON(handler, http.MethodGet, "/api/v1/repos/Example/App/webhook-secret", "", "admin-token")
	var view struct{ Secret string }
	if err := json.Unmarshal(res.Body.Bytes(), &view); err != nil || res.Code != http.StatusOK || len(view.Secret) != 64 {
		t.Fatalf("webhook secret: %d %s", res.Code, res.Body)
	}
	if res := doJSON(handler, http.MethodGet, "/api/v1/repos/example/app/webhook-secret", "", "agent-token"); res.Code != http.StatusUnauthorized {
		t.Fatalf("webhook secret without the admin token: %d", res.Code)
	}
	for name, secret := range map[string]string{"the root secret": "FAKE-root-secret", "another repository's": srv.webhookSecret("example/private"), "none": ""} {
		if res := pushEvent(t, handler, "example/app", head, secret); res.Code != http.StatusUnauthorized {
			t.Errorf("signed with %s: got %d", name, res.Code)
		}
	}
	if count := deploymentCount(t, st); count != 0 {
		t.Fatalf("%d deployments after rejected webhooks", count)
	}
	if res := pushEvent(t, handler, "example/app", head, view.Secret); res.Code != http.StatusAccepted || deploymentCount(t, st) != 1 {
		t.Fatalf("own secret: %d %s", res.Code, res.Body)
	}
}

func TestWebhookDeploysOnlyTheBranchTipOnce(t *testing.T) {
	srv, handler, st := newManualDeployTestServer(t)
	srv.cfg.WebhookSecret = "FAKE-root-secret"
	secret := srv.webhookSecret("example/app")
	repo := newLocalForgeRepo(t, "app", "main")
	configureGitInsteadOf(t, "https://github.com/example/app.git", repo)
	old := gitOutput(t, repo, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(repo, "README"), "x")
	gitRun(t, repo, "add", "README")
	gitRun(t, repo, "commit", "-m", "second")
	head := gitOutput(t, repo, "rev-parse", "HEAD")
	// GitHub also serves commits that are on no branch, such as those of pull requests from forks.
	gitRun(t, repo, "checkout", "-q", "--detach")
	gitRun(t, repo, "commit", "-q", "--allow-empty", "-m", "from a fork")
	foreign := gitOutput(t, repo, "rev-parse", "HEAD")
	gitRun(t, repo, "checkout", "-q", "main")

	for _, commit := range []string{old, foreign} {
		if res := pushEvent(t, handler, "example/app", commit, secret); res.Code != http.StatusAccepted || !strings.Contains(res.Body.String(), `"ignored"`) {
			t.Fatalf("commit %s: %d %s", commit, res.Code, res.Body)
		}
	}
	if count := deploymentCount(t, st); count != 0 {
		t.Fatalf("%d deployments of commits that are not the tip", count)
	}
	for range 2 {
		if res := pushEvent(t, handler, "example/app", head, secret); res.Code != http.StatusAccepted {
			t.Fatalf("tip: %d %s", res.Code, res.Body)
		}
	}
	if count := deploymentCount(t, st); count != 1 {
		t.Fatalf("the same event created %d deployments", count)
	}
	if _, err := st.FailDeployment(context.Background(), 1, "pending", "test", false); err != nil {
		t.Fatal(err)
	}
	if res := pushEvent(t, handler, "example/app", head, secret); res.Code != http.StatusAccepted || deploymentCount(t, st) != 2 {
		t.Fatalf("redelivery after a failure: %d %s", res.Code, res.Body)
	}
}

func TestAppNameBelongsToItsFirstRepository(t *testing.T) {
	ctx := context.Background()
	srv, handler, st := newManualDeployTestServer(t)
	repo := newLocalForgeRepo(t, "app", "main")
	configureGitInsteadOf(t, "https://github.com/example/", filepath.Dir(repo)+"/")
	if err := os.Symlink(repo, filepath.Join(filepath.Dir(repo), "app.git")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(repo, filepath.Join(filepath.Dir(repo), "private.git")); err != nil {
		t.Fatal(err)
	}
	deploy := func(repo string) int {
		return doJSON(handler, http.MethodPost, "/api/v1/deployments", `{"repo":"`+repo+`"}`, "admin-token").Code
	}
	putSecret := func(body string) int {
		return doJSON(handler, http.MethodPut, "/api/v1/apps/app/secrets/KEY", body, "admin-token").Code
	}
	if code := putSecret(`{"value":"FAKE"}`); code != http.StatusConflict {
		t.Fatalf("a secret for an app without an owner: %d", code)
	}
	if code := putSecret(`{"value":"FAKE","repo":"other/repo"}`); code != http.StatusForbidden {
		t.Fatalf("a secret for a repository that is not allowed: %d", code)
	}
	if code := putSecret(`{"value":"FAKE","repo":"example/app"}`); code != http.StatusOK {
		t.Fatalf("a secret with its repository: %d", code)
	}
	if code := putSecret(`{"value":"FAKE","repo":"example/private"}`); code != http.StatusConflict {
		t.Fatalf("a secret claimed by another repository: %d", code)
	}
	if code := deploy("example/private"); code != http.StatusConflict {
		t.Fatalf("another repository took the name: %d", code)
	}
	if code := deploy("example/app"); code != http.StatusAccepted {
		t.Fatalf("the owner cannot deploy: %d", code)
	}
	if code := putSecret(`{"value":"FAKE-2"}`); code != http.StatusOK {
		t.Fatalf("a secret of a deployed app: %d", code)
	}

	if code := doJSON(handler, http.MethodDelete, "/api/v1/apps/app", "", "admin-token").Code; code != http.StatusConflict {
		t.Fatalf("an active app was released: %d", code)
	}
	if owner, _, err := st.AppOwner(ctx, "app"); err != nil || owner != "example/app" {
		t.Fatalf("a refused release changed the owner to %q (%v)", owner, err)
	}
	if _, err := st.FailDeployment(ctx, 1, "pending", "test", false); err != nil {
		t.Fatal(err)
	}
	if code := doJSON(handler, http.MethodDelete, "/api/v1/apps/app", "", "admin-token").Code; code != http.StatusOK {
		t.Fatalf("release: %d", code)
	}
	if keys, err := st.ListSecretKeys(ctx, "app"); err != nil || len(keys) != 0 {
		t.Fatalf("secrets survived the release: %v (%v)", keys, err)
	}

	// The first owner's old deployment must not come back under a name it no longer owns.
	if err := st.ClaimApp(ctx, "app", "example/private"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RetryDeployment(ctx, 1); err != nil {
		t.Fatal(err)
	}
	srv.cfg.MaxScheduleBatch = 10
	if err := srv.schedulePending(ctx); err != nil {
		t.Fatal(err)
	}
	assertDeploymentStatus(t, st, 1, "failed")
	if code := deploy("example/private"); code != http.StatusAccepted {
		t.Fatalf("a released name cannot be used: %d", code)
	}
}

func TestManifestMustBeASmallRegularFile(t *testing.T) {
	path := func(name string) string { return filepath.Join(t.TempDir(), name) }
	large, exact, device, link, directory, fifo := path("large"), path("exact"), path("device"), path("link"), path("dir"), path("fifo")
	writeFile(t, large, strings.Repeat("a", maxManifestBytes+1))
	writeFile(t, exact, strings.Repeat("a", maxManifestBytes))
	if err := errors.Join(os.Symlink("/dev/zero", device), os.Symlink(exact, link), os.Mkdir(directory, 0700), syscall.Mkfifo(fifo, 0600)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{large, device, link, directory, fifo, path("missing")} {
		if _, err := readManifest(bad); err == nil {
			t.Errorf("%s was read", filepath.Base(bad))
		}
	}
	if data, err := readManifest(exact); err != nil || len(data) != maxManifestBytes {
		t.Errorf("a file of the maximum size: %d bytes, %v", len(data), err)
	}
}
