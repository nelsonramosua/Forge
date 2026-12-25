package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStoreDeploymentAndTaskLifecycle(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "forge.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertAgent(ctx, Agent{
		ID:             "worker-1",
		Hostname:       "worker-1",
		Address:        "127.0.0.1",
		CPUCapacity:    2,
		MemoryCapacity: 1024 * 1024 * 1024,
	}); err != nil {
		t.Fatal(err)
	}
	deployment, err := st.CreateDeployment(ctx, Deployment{
		AppName:    "myapp",
		RepoURL:    "https://example.com/repo.git",
		CommitSHA:  "abc123",
		Branch:     "main",
		Status:     "pending",
		ConfigJSON: "{}",
		Host:       "myapp.forge.localhost",
	})
	if err != nil {
		t.Fatal(err)
	}
	if deployment.ID == 0 {
		t.Fatal("expected deployment id")
	}
	if _, err := st.AssignDeployment(ctx, deployment.ID, "worker-1", "{}"); err != nil {
		t.Fatal(err)
	}
	claimed, err := st.ClaimNextTask(ctx, "worker-1")
	if err != nil {
		t.Fatal(err)
	}
	if claimed == nil || claimed.DeploymentID != deployment.ID || claimed.Status != "in_progress" {
		t.Fatalf("unexpected claimed task: %+v", claimed)
	}
	active, err := st.ActiveTaskCountsByAgent(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if active["worker-1"] != 1 {
		t.Fatalf("expected one active task for worker-1, got %+v", active)
	}
	finish := func(id int64) error {
		_, err := st.FinishTask(ctx, id, Outcome{Succeeded: true, Port: 20000, RunPayload: "{}"})
		return err
	}
	if err := finish(claimed.ID); err != nil {
		t.Fatal(err)
	}
	if err := finish(claimed.ID); err != ErrTaskAlreadyCompleted {
		t.Fatalf("expected ErrTaskAlreadyCompleted, got %v", err)
	}
	ports, err := st.UsedTargetPorts(ctx, "worker-1")
	if err != nil {
		t.Fatal(err)
	}
	if !ports[20000] {
		t.Fatalf("expected target port to be tracked, got %+v", ports)
	}
	counts, err := st.TaskCounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if counts["succeeded"] != 1 {
		t.Fatalf("unexpected task counts: %+v", counts)
	}
}

func TestRepoCredentialLifecycle(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "forge.db"))
	if err != nil {
		t.Fatal(err)
	}
	cred := RepoCredential{
		RepoFullName: "example/private",
		Nonce:        "nonce",
		Ciphertext:   "ciphertext",
	}
	if err := st.SetRepoCredential(ctx, cred); err != nil {
		t.Fatal(err)
	}
	if has, err := st.HasRepoCredential(ctx, cred.RepoFullName); err != nil || !has {
		t.Fatalf("expected credential to exist, has=%v err=%v", has, err)
	}
	got, ok, err := st.GetRepoCredential(ctx, cred.RepoFullName)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || got.Nonce != cred.Nonce || got.Ciphertext != cred.Ciphertext {
		t.Fatalf("unexpected credential: ok=%v got=%+v", ok, got)
	}
	if err := st.DeleteRepoCredential(ctx, cred.RepoFullName); err != nil {
		t.Fatal(err)
	}
	if has, err := st.HasRepoCredential(ctx, cred.RepoFullName); err != nil || has {
		t.Fatalf("expected credential to be deleted, has=%v err=%v", has, err)
	}
}

func TestAllowedRepoLifecycle(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "forge.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertAllowedRepo(ctx, "example/admin-app", "admin"); err != nil {
		t.Fatal(err)
	}
	repos, err := st.ListAllowedRepos(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(repos) != 1 || repos[0].RepoFullName != "example/admin-app" || repos[0].Source != "admin" {
		t.Fatalf("unexpected allowed repos: %+v", repos)
	}
	if err := st.DeleteAllowedRepo(ctx, "example/admin-app"); err != nil {
		t.Fatal(err)
	}
	repos, err = st.ListAllowedRepos(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(repos) != 0 {
		t.Fatalf("expected allowed repo to be deleted, got %+v", repos)
	}
}

func TestLatestRunningDeploymentPerAppReturnsActiveDeployment(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "forge.db"))
	if err != nil {
		t.Fatal(err)
	}
	first, err := st.CreateDeployment(ctx, Deployment{
		AppName:   "app",
		RepoURL:   "https://example.com/repo.git",
		CommitSHA: "abc123",
		Branch:    "main",
		Status:    "running",
		Host:      "app.forge.localhost",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.CreateDeployment(ctx, Deployment{
		AppName:   "app",
		RepoURL:   "https://example.com/repo.git",
		CommitSHA: "def456",
		Branch:    "main",
		Status:    "failed",
		Host:      "app.forge.localhost",
	})
	if err != nil {
		t.Fatal(err)
	}
	second, err := st.CreateDeployment(ctx, Deployment{
		AppName:   "app",
		RepoURL:   "https://example.com/repo.git",
		CommitSHA: "fedcba",
		Branch:    "main",
		Status:    "running",
		Host:      "app.forge.localhost",
	})
	if err != nil {
		t.Fatal(err)
	}
	deployments, err := st.LatestRunningDeploymentPerApp(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(deployments) != 1 {
		t.Fatalf("expected one active deployment, got %+v", deployments)
	}
	if deployments[0].ID != second.ID {
		t.Fatalf("expected newest running deployment %d, got %+v", second.ID, deployments)
	}
	if deployments[0].AppName != "app" {
		t.Fatalf("unexpected app view: %+v", deployments[0])
	}
	if first.ID == 0 {
		t.Fatal("expected first deployment to exist")
	}
}

func TestRepoCredentialMigrationRunsOnExistingDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "forge.db")
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS legacy_marker (id INTEGER PRIMARY KEY);`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetRepoCredential(ctx, RepoCredential{
		RepoFullName: "example/private",
		Nonce:        "nonce",
		Ciphertext:   "ciphertext",
	}); err != nil {
		t.Fatal(err)
	}
}

func TestDatabaseFilesArePrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forge.db")
	if err := os.WriteFile(path, nil, 0644); err != nil { // #nosec G306 -- the test needs a readable file to start from.
		t.Fatal(err)
	}
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	files, err := filepath.Glob(path + "*")
	if err != nil || len(files) < 2 {
		t.Fatalf("expected the database and its WAL, got %v (%v)", files, err)
	}
	for _, file := range files {
		info, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0600 {
			t.Errorf("%s has mode %o", file, info.Mode().Perm())
		}
	}
}

func TestMigrationsRunOnceAndRefuseNewerDatabases(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forge.db")
	for range 2 {
		st, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		var version int
		if err := st.db.QueryRowContext(context.Background(), `PRAGMA user_version;`).Scan(&version); err != nil || version != 10 {
			t.Fatalf("version %d, error %v", version, err)
		}
		_ = st.Close()
	}
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(context.Background(), `PRAGMA user_version=99;`); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	if _, err := Open(path); err == nil {
		t.Fatal("a database from a newer version was opened")
	}
}

func TestLogsArePrunedByTheirOwnAge(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "forge.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertAgent(ctx, Agent{ID: "worker-1", Hostname: "worker-1"}); err != nil {
		t.Fatal(err)
	}
	d, err := st.CreateDeployment(ctx, Deployment{AppName: "app", Status: "running", ConfigJSON: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	task, err := st.CreateTask(ctx, Task{DeploymentID: d.ID, AgentID: "worker-1", Type: "run", PayloadJSON: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range []string{"old", "new"} {
		if _, err := st.AddTaskEvent(ctx, TaskEvent{TaskID: task.ID, DeploymentID: d.ID, RequestID: "r", Message: message}); err != nil {
			t.Fatal(err)
		}
	}
	// The app was deployed long ago and one line is from then.
	for _, query := range []string{`UPDATE deployments SET updated_at='2020-01-01T00:00:00Z';`, `UPDATE task_events SET created_at='2020-01-01T00:00:00Z' WHERE message='old';`} {
		if _, err := st.db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.PruneTaskEventsBefore(ctx, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	events, err := st.ListTaskEventsByDeployment(ctx, d.ID, 10, 0)
	if err != nil || len(events) != 1 || events[0].Message != "new" {
		t.Fatalf("left %+v, error %v", events, err)
	}
	var metadata int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_event_metadata;`).Scan(&metadata); err != nil || metadata != 1 {
		t.Fatalf("%d metadata rows, error %v", metadata, err)
	}
}
