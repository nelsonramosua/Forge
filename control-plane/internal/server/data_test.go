package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"forge/control-plane/internal/store"
)

type volumeFields struct {
	Volume int64  `json:"volume"`
	New    bool   `json:"new_volume"`
	Data   any    `json:"data"`
	Type   string `json:"type"`
	ID     int64  `json:"id"`
}

// take claims the next task and returns what it says about the volume.
func (w *worker) take(kind string) volumeFields {
	w.t.Helper()
	res := doJSON(w.handler, http.MethodGet, "/api/v1/agents/"+w.id+"/tasks", "", w.token)
	var fields volumeFields
	if err := json.Unmarshal(res.Body.Bytes(), &fields); err != nil || fields.Type != kind || fields.Data != nil {
		w.t.Fatalf("want %s, got %d %s", kind, res.Code, res.Body)
	}
	return fields
}

func (w *worker) as(id string, token string) *worker {
	other := *w
	other.id, other.token = id, token
	return &other
}

func (w *worker) forgetData() int {
	return doJSON(w.handler, http.MethodDelete, "/api/v1/apps/app/data", "", "admin-token").Code
}

func TestDataBelongsToTheAppAndSurvivesDeployments(t *testing.T) {
	t.Parallel()
	w := newWorker(t, "")
	w.data = true
	first := w.push()
	build := w.take("build")
	w.complete(build.ID, "succeeded")
	run := w.take("run")
	if build.Volume <= 0 || !build.New || run.Volume != build.Volume || !run.New {
		t.Fatalf("build %+v, run %+v", build, run)
	}
	w.complete(run.ID, "succeeded")
	w.status(first, "running")
	if view := doJSON(w.handler, http.MethodGet, "/api/v1/apps", "", "admin-token").Body.String(); !strings.Contains(view, fmt.Sprintf(`"data_worker":"worker-1","data_directory":"app/%d"`, run.Volume)) {
		t.Fatalf("the list of apps does not say where the data is: %s", view)
	}

	w.push()
	if again := w.take("build"); again.Volume != run.Volume || again.New {
		t.Fatalf("second version got %+v, want volume %d", again, run.Volume)
	}
	if code := w.forgetData(); code != http.StatusConflict {
		t.Fatalf("forgetting data in use gave %d", code)
	}
}

func TestAppWaitsForTheWorkerWithItsData(t *testing.T) {
	t.Parallel()
	w := newWorker(t, "")
	w.data = true
	first := w.deploy()
	other := w.as("worker-2", "other-agent-token")
	other.register()
	// The first worker is full, so without data the app would move.
	w.srv.cfg.MaxTasksPerAgent = 1
	w.cancel(first)
	second := w.push()
	w.status(second, "pending")
	other.idle()
	w.do("stop", first, "succeeded")
	w.schedule()
	w.do("build", second, "succeeded")
	w.do("run", second, "succeeded")

	// The worker is removed for good.
	w.srv.cfg.Agents = w.srv.cfg.Agents[1:]
	third := w.push()
	w.later(0)
	w.status(third, "pending")
	view := doJSON(w.handler, http.MethodGet, "/api/v1/apps", "", "admin-token").Body.String()
	if !strings.Contains(view, "waiting for the worker worker-1") {
		t.Fatalf("no reason in %s", view)
	}
	w.cancel(third)
	if code := w.forgetData(); code != http.StatusOK {
		t.Fatalf("forget: %d", code)
	}
	if code := w.forgetData(); code != http.StatusNotFound {
		t.Fatalf("forget twice: %d", code)
	}
	fourth := w.push()
	if build := other.take("build"); !build.New {
		t.Fatalf("%+v", build)
	}
	w.status(fourth, "building")
	if view := doJSON(w.handler, http.MethodGet, "/api/v1/apps", "", "admin-token").Body.String(); strings.Contains(view, "waiting for") {
		t.Fatalf("the reason is still in %s", view)
	}
}

func TestVersionsThatStartTogetherShareOneWorker(t *testing.T) {
	t.Parallel()
	w := newWorker(t, "")
	other := w.as("worker-2", "other-agent-token")
	other.register()
	w.data = true
	w.srv.cfg.MaxTasksPerAgent = 1
	first := w.push()
	agent := w
	if d, _, err := w.st.GetDeployment(t.Context(), first); err != nil || d.AssignedAgentID == "worker-2" {
		agent = other
	}
	agent.do("build", first, "succeeded")
	agent.do("run", first, "succeeded")
	second := w.push()
	agent.do("build", second, "succeeded")
	agent.do("run", second, "failed")
	agent.do("stop", second, "succeeded")
	if _, err := w.st.FailDeployment(t.Context(), first, "running", "crashed", true); err != nil {
		t.Fatal(err)
	}
	agent.do("stop", first, "succeeded")
	// Both may be retried, and neither has data any more.
	if code := w.forgetData(); code != http.StatusOK {
		t.Fatalf("forget: %d", code)
	}
	w.later(5 * time.Minute)
	data, found, err := w.st.AppData(t.Context(), "app")
	if err != nil || !found || data.Used {
		t.Fatalf("%+v %v %v", data, found, err)
	}
	statuses := map[string]int{}
	for _, id := range []int64{first, second} {
		d, _, err := w.st.GetDeployment(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if d.Status == "building" && d.AssignedAgentID != data.AgentID {
			t.Fatalf("deployment %d is on %s, the data on %s", id, d.AssignedAgentID, data.AgentID)
		}
		statuses[d.Status]++
	}
	if statuses["building"] != 1 || statuses["pending"] != 1 {
		t.Fatalf("one should build and one wait for the same worker: %v", statuses)
	}
	if _, err := w.st.AssignDeployment(t.Context(), max(first, second), map[string]string{"worker-1": "worker-2", "worker-2": "worker-1"}[data.AgentID], "{}"); err == nil {
		t.Fatal("the second version was given to the other worker")
	}
}

func TestDataMayBeMissingUntilAVersionServed(t *testing.T) {
	t.Parallel()
	w := newWorker(t, "")
	w.data = true
	id := w.push()
	w.do("build", id, "succeeded")
	w.do("run", id, "failed")
	w.do("stop", id, "succeeded")
	w.push()
	if build := w.take("build"); build.Volume == 0 || !build.New {
		t.Fatalf("%+v", build)
	}
}

func TestVersionWithoutDataLeavesItAlone(t *testing.T) {
	t.Parallel()
	w := newWorker(t, "")
	w.data = true
	w.deploy()
	w.data = false
	w.push()
	if build := w.take("build"); build.Volume != 0 {
		t.Fatalf("%+v", build)
	}
	if data, found, err := w.st.AppData(t.Context(), "app"); err != nil || !found || !data.Used {
		t.Fatalf("%+v %v %v", data, found, err)
	}
}

func TestReleasedNameGetsOtherData(t *testing.T) {
	t.Parallel()
	w := newWorker(t, "")
	w.data = true
	id := w.deploy()
	before, _, _ := w.st.AppData(t.Context(), "app")
	w.cancel(id)
	if err := w.st.ReleaseApp(t.Context(), "app"); err != store.ErrAppActive {
		t.Fatalf("released while its process may still write: %v", err)
	}
	w.do("stop", id, "succeeded")
	if err := w.st.ReleaseApp(t.Context(), "app"); err != nil {
		t.Fatal(err)
	}
	w.push()
	if after := w.take("build"); after.Volume == before.Volume || !after.New {
		t.Fatalf("before %+v, after %+v", before, after)
	}
}
