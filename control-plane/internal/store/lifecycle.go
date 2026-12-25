package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Values of Deployment.AgentState.
const (
	AgentStateTree    = "tree"
	AgentStateStarted = "started"
)

const (
	retryBaseDelay = 30 * time.Second
	retryMaxDelay  = 15 * time.Minute
	stopPayload    = `{"action":"stop"}`
	isStop         = `COALESCE(json_extract(payload_json, '$.action'), '')='stop'`
	hasData        = `COALESCE(json_extract(config_json, '$.data'), 0)`
	isActive       = `status IN ('pending', 'in_progress')`
	// wasLive tells whether a deployment d has ever served.
	wasLive = `EXISTS (SELECT 1 FROM tasks WHERE deployment_id=d.id AND type='run' AND status='succeeded' AND NOT ` + isStop + `)`
	// isCurrent selects the deployments d that matter for an app: the newest one, and the last one that has served, which keeps the app up while newer ones fail.
	isCurrent = `(NOT EXISTS (SELECT 1 FROM deployments n WHERE n.app_name=d.app_name AND n.id>d.id)
  OR (` + wasLive + ` AND NOT EXISTS (SELECT 1 FROM deployments n JOIN tasks ON deployment_id=n.id WHERE n.app_name=d.app_name AND n.id>d.id AND tasks.type='run' AND tasks.status='succeeded' AND NOT ` + isStop + `)))`
)

var (
	ErrTaskAlreadyCompleted = errors.New("task already completed")
	ErrStopPending          = errors.New("the previous process of this deployment has not been stopped yet")
	ErrNotNewest            = errors.New("a newer deployment of this app exists; use rollback to deploy this commit again")
	ErrWrongState           = errors.New("the deployment is not in a state that allows this")
)

// allowedFrom lists the states that may precede each state. Only a finished stop leaves "stopping", so nothing can bring back an app that is being stopped.
var allowedFrom = map[string][]string{
	"building":  {"pending"},
	"deploying": {"building"},
	"running":   {"deploying"},
	"stopping":  {"building", "deploying", "running", "failed"},
	"stopped":   {"pending", "stopping", "failed"},
	"failed":    {"pending", "building", "deploying", "running"},
	"pending":   {"failed", "stopped"},
}

// Outcome is what an agent reports about a finished task. Port and RunPayload are needed after a successful build.
type Outcome struct {
	Succeeded  bool
	Message    string
	RequestID  string
	Port       int
	RunPayload string
}

// transition changes deployments and their tasks inside one transaction, so that a crash or a concurrent request never sees half of a change.
type transition struct {
	ctx     context.Context
	tx      *sql.Tx
	now     string
	changed []Deployment
}

// transition runs work and returns the deployments whose status changed.
func (s *Store) transition(ctx context.Context, work func(*transition) error) ([]Deployment, error) {
	t := &transition{ctx: ctx}
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		// Read the clock while holding the write lock, so that times follow the order of the changes.
		t.tx, t.now = tx, timestamp(time.Now())
		return work(t)
	})
	if err != nil {
		return nil, err
	}
	return t.changed, nil
}

func (t *transition) exec(query string, args ...any) error {
	_, err := t.tx.ExecContext(t.ctx, query, args...)
	return err
}

func (t *transition) exists(query string, args ...any) (bool, error) {
	var found bool
	err := t.tx.QueryRowContext(t.ctx, `SELECT EXISTS(`+query+`);`, args...).Scan(&found)
	return found, err
}

func (t *transition) deployment(id int64) (Deployment, error) {
	return scanDeployment(t.tx.QueryRowContext(t.ctx, `SELECT * FROM deployments WHERE id=?;`, id))
}

func (t *transition) deployments(query string, args ...any) ([]Deployment, error) {
	rows, err := t.tx.QueryContext(t.ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanDeployments(rows)
}

func (t *transition) tasks(query string, args ...any) ([]Task, error) {
	rows, err := t.tx.QueryContext(t.ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var tasks []Task
	for rows.Next() {
		task, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}

func (t *transition) setStatus(d *Deployment, status string) error {
	if !slices.Contains(allowedFrom[status], d.Status) {
		return fmt.Errorf("%w: deployment %d cannot go from %q to %q", ErrWrongState, d.ID, d.Status, status)
	}
	if err := t.exec(`UPDATE deployments SET status=?, updated_at=? WHERE id=?;`, status, t.now, d.ID); err != nil {
		return err
	}
	d.Status = status
	t.changed = append(t.changed, *d)
	return nil
}

func (t *transition) setHealth(id int64, status string, reason string) error {
	return t.exec(`
INSERT INTO deployment_health_observations(deployment_id, status, reason, checked_at, updated_at) VALUES(?, ?, ?, ?, ?)
ON CONFLICT(deployment_id) DO UPDATE SET status=excluded.status, reason=excluded.reason, checked_at=excluded.checked_at, updated_at=excluded.updated_at;
`, id, status, reason, t.now, t.now)
}

func (t *transition) addTask(d Deployment, taskType string, payload string) error {
	return t.exec(`INSERT INTO tasks(deployment_id, agent_id, type, status, payload_json, created_at, updated_at) VALUES(?, ?, ?, 'pending', ?, ?, ?);`,
		d.ID, d.AssignedAgentID, taskType, payload, t.now, t.now)
}

// endWork cancels the open builds and runs of a deployment and queues a stop if the agent may hold something of it. An agent works through its tasks in order, so the stop also covers a task it is still busy with.
func (t *transition) endWork(d Deployment) error {
	if err := t.exec(`UPDATE tasks SET status='failed', completed_at=?, updated_at=? WHERE deployment_id=? AND `+isActive+` AND NOT `+isStop+`;`, t.now, t.now, d.ID); err != nil {
		return err
	}
	if d.AssignedAgentID == "" || d.AgentState == "" {
		return nil
	}
	queued, err := t.exists(`SELECT 1 FROM tasks WHERE deployment_id=? AND agent_id=? AND status='pending' AND `+isStop, d.ID, d.AssignedAgentID)
	if err != nil || queued {
		return err
	}
	return t.addTask(d, "run", stopPayload)
}

func (t *transition) fail(d *Deployment, reason string, retryable bool) error {
	if reason == "" {
		reason = "deployment failed"
	}
	if err := t.setStatus(d, "failed"); err != nil {
		return err
	}
	if err := t.endWork(*d); err != nil {
		return err
	}
	if err := t.setHealth(d.ID, "unhealthy", reason); err != nil {
		return err
	}
	if !retryable {
		return t.exec(`DELETE FROM deployment_retry_state WHERE deployment_id=?;`, d.ID)
	}
	var attempts int
	if err := t.tx.QueryRowContext(t.ctx, `SELECT COALESCE(MAX(attempt_count), 0) + 1 FROM deployment_retry_state WHERE deployment_id=?;`, d.ID).Scan(&attempts); err != nil {
		return err
	}
	return t.exec(`
INSERT INTO deployment_retry_state(deployment_id, attempt_count, next_retry_at, last_failure_reason, created_at, updated_at) VALUES(?, ?, ?, ?, ?, ?)
ON CONFLICT(deployment_id) DO UPDATE SET attempt_count=excluded.attempt_count, next_retry_at=excluded.next_retry_at, last_failure_reason=excluded.last_failure_reason, updated_at=excluded.updated_at;
`, d.ID, attempts, timestamp(time.Now().Add(retryDelay(attempts))), reason, t.now, t.now)
}

// stop ends a deployment for good. It is "stopping" until the agent has confirmed that nothing is left.
func (t *transition) stop(d *Deployment) error {
	if d.Status == "stopping" || d.Status == "stopped" {
		return nil
	}
	next := "stopping"
	if d.AssignedAgentID == "" || d.AgentState == "" {
		next = "stopped"
	}
	if err := t.setStatus(d, next); err != nil {
		return err
	}
	if err := t.exec(`DELETE FROM deployment_retry_state WHERE deployment_id=?;`, d.ID); err != nil {
		return err
	}
	return t.endWork(*d)
}

// clean records that nothing of a deployment is left on an agent. A deployment that was queued again since is not affected.
func (t *transition) clean(d *Deployment, agentID string) error {
	if d.AssignedAgentID != agentID || !slices.Contains([]string{"stopping", "stopped", "failed"}, d.Status) {
		return nil
	}
	if err := t.exec(`UPDATE deployments SET agent_state='' WHERE id=?;`, d.ID); err != nil {
		return err
	}
	d.AgentState = ""
	if d.Status == "stopping" {
		return t.setStatus(d, "stopped")
	}
	return nil
}

// abort ends a task that its agent will not finish. A stop goes back to the queue, because it can be repeated.
func (t *transition) abort(task Task, reason string) error {
	if taskIsStop(task) {
		return t.exec(`UPDATE tasks SET status='pending', updated_at=? WHERE id=?;`, t.now, task.ID)
	}
	d, err := t.deployment(task.DeploymentID)
	if err != nil {
		return err
	}
	if _, err := addTaskEvent(t.ctx, t.tx, TaskEvent{TaskID: task.ID, DeploymentID: d.ID, RequestID: fmt.Sprintf("task-%d", task.ID), Level: "error", Message: reason}); err != nil {
		return err
	}
	if d.Status != "building" && d.Status != "deploying" {
		return t.exec(`UPDATE tasks SET status='failed', completed_at=?, updated_at=? WHERE id=?;`, t.now, t.now, task.ID)
	}
	return t.fail(&d, reason, true)
}

// AssignDeployment gives a pending deployment to an agent and queues its build.
func (s *Store) AssignDeployment(ctx context.Context, id int64, agentID string, payload string) ([]Deployment, error) {
	return s.transition(ctx, func(t *transition) error {
		d, err := t.deployment(id)
		if err != nil {
			return err
		}
		if usesData, err := t.exists(`SELECT 1 FROM deployments WHERE id=? AND `+hasData, id); err != nil {
			return err
		} else if usesData {
			if err := t.placeAppData(d.AppName, agentID); err != nil {
				return err
			}
		}
		d.AssignedAgentID, d.AgentState = agentID, AgentStateTree
		if err := t.setStatus(&d, "building"); err != nil {
			return err
		}
		if err := t.exec(`UPDATE deployments SET assigned_agent_id=?, agent_state=? WHERE id=?;`, agentID, AgentStateTree, id); err != nil {
			return err
		}
		// It may say why the deployment had to wait.
		if err := t.exec(`DELETE FROM deployment_health_observations WHERE deployment_id=?;`, id); err != nil {
			return err
		}
		return t.addTask(d, "build", payload)
	})
}

// FinishTask records the result of a task and everything that follows from it: a build is followed by a run, a run makes the deployment "running", and a failure queues a stop and a retry.
func (s *Store) FinishTask(ctx context.Context, taskID int64, outcome Outcome) ([]Deployment, error) {
	return s.transition(ctx, func(t *transition) error {
		task, err := scanTask(t.tx.QueryRowContext(ctx, `SELECT * FROM tasks WHERE id=?;`, taskID))
		if err != nil {
			return err
		}
		if !task.CompletedAt.IsZero() {
			return ErrTaskAlreadyCompleted
		}
		status := "failed"
		if outcome.Succeeded {
			status = "succeeded"
		}
		if err := t.exec(`UPDATE tasks SET status=?, completed_at=?, updated_at=? WHERE id=?;`, status, t.now, t.now, taskID); err != nil {
			return err
		}
		if outcome.Message != "" {
			if _, err := addTaskEvent(ctx, t.tx, TaskEvent{TaskID: taskID, DeploymentID: task.DeploymentID, RequestID: outcome.RequestID, Level: status, Message: outcome.Message}); err != nil {
				return err
			}
		}
		d, err := t.deployment(task.DeploymentID)
		if err != nil {
			return err
		}
		switch {
		case taskIsStop(task):
			if !outcome.Succeeded {
				return nil // QueueMissingStops tries again.
			}
			return t.clean(&d, task.AgentID)
		case d.Status != map[string]string{"build": "building", "run": "deploying"}[task.Type]:
			return nil // Every change of state cancels the open tasks, so this result has no effect any more.
		case !outcome.Succeeded:
			return t.fail(&d, outcome.Message, true)
		case task.Type == "build":
			d.TargetPort, d.AgentState = outcome.Port, AgentStateStarted
			if err := t.setStatus(&d, "deploying"); err != nil {
				return err
			}
			if err := t.exec(`UPDATE deployments SET target_port=?, agent_state=? WHERE id=?;`, outcome.Port, AgentStateStarted, d.ID); err != nil {
				return err
			}
			return t.addTask(d, "run", outcome.RunPayload)
		default:
			if err := t.setStatus(&d, "running"); err != nil {
				return err
			}
			// From now on the app must not start if its data is missing.
			if err := t.exec(`UPDATE app_data SET used=1 WHERE app_name=? AND EXISTS (SELECT 1 FROM deployments WHERE id=? AND `+hasData+`);`, d.AppName, d.ID); err != nil {
				return err
			}
			return t.setHealth(d.ID, "healthy", "") // ForgetFailures resets the retries once the app has proved stable.
		}
	})
}

// FailDeployment fails a deployment only if it is still in the state that the caller saw.
func (s *Store) FailDeployment(ctx context.Context, id int64, seen string, reason string, retryable bool) ([]Deployment, error) {
	return s.transition(ctx, func(t *transition) error {
		d, err := t.deployment(id)
		if err != nil || d.Status != seen {
			return err
		}
		return t.fail(&d, reason, retryable)
	})
}

// StopDeployment stops a deployment in any state and also cancels its retries.
func (s *Store) StopDeployment(ctx context.Context, id int64) (Deployment, []Deployment, error) {
	var d Deployment
	changed, err := s.transition(ctx, func(t *transition) error {
		var err error
		if d, err = t.deployment(id); err != nil {
			return err
		}
		return t.stop(&d)
	})
	return d, changed, err
}

// StopOlder stops the running deployments of an app that are older than the given one, provided that this one still runs.
func (s *Store) StopOlder(ctx context.Context, current Deployment) ([]Deployment, error) {
	return s.transition(ctx, func(t *transition) error {
		older, err := t.deployments(`SELECT * FROM deployments WHERE app_name=? AND id<? AND status='running' AND EXISTS(SELECT 1 FROM deployments WHERE id=? AND status='running');`, current.AppName, current.ID, current.ID)
		if err != nil {
			return err
		}
		for i := range older {
			if err := t.stop(&older[i]); err != nil {
				return err
			}
		}
		return nil
	})
}

// RetryDeployment queues a deployment again and forgets its earlier failures.
func (s *Store) RetryDeployment(ctx context.Context, id int64) ([]Deployment, error) {
	return s.retry(ctx, id, true)
}

// QueueDeploymentRetry queues a deployment again and keeps counting its failures.
func (s *Store) QueueDeploymentRetry(ctx context.Context, id int64) ([]Deployment, error) {
	return s.retry(ctx, id, false)
}

// retry waits while a process of the last attempt may still run. Files alone do not matter: the same agent deletes them first, because the stop is ahead in its queue.
func (s *Store) retry(ctx context.Context, id int64, forget bool) ([]Deployment, error) {
	return s.transition(ctx, func(t *transition) error {
		d, err := t.deployment(id)
		if err != nil {
			return err
		}
		if d.Status != "failed" && d.Status != "stopped" {
			return fmt.Errorf("%w: only a failed or stopped deployment can be retried, and this one is %s", ErrWrongState, d.Status)
		}
		if d.AgentState == AgentStateStarted {
			return ErrStopPending
		}
		if current, err := t.exists(`SELECT 1 FROM deployments d WHERE id=? AND `+isCurrent, id); err != nil {
			return err
		} else if !current {
			return ErrNotNewest
		}
		d.AssignedAgentID, d.AgentState, d.TargetPort = "", "", 0
		if err := t.setStatus(&d, "pending"); err != nil {
			return err
		}
		if err := t.exec(`UPDATE deployments SET assigned_agent_id='', agent_state='', target_port=0 WHERE id=?;`, id); err != nil {
			return err
		}
		if err := t.exec(`DELETE FROM deployment_health_observations WHERE deployment_id=?;`, id); err != nil || !forget {
			return err
		}
		return t.exec(`DELETE FROM deployment_retry_state WHERE deployment_id=?;`, id)
	})
}

// FailedCurrentDeployments returns the failed deployments that may be retried. An older one than these cannot replace a newer version.
func (s *Store) FailedCurrentDeployments(ctx context.Context) ([]Deployment, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT * FROM deployments d WHERE status='failed' AND `+isCurrent+` ORDER BY id;`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanDeployments(rows)
}

// ForgetFailures resets the retries of a deployment that has been running since the cutoff. Resetting them at the start would restart an app that keeps crashing for ever.
func (s *Store) ForgetFailures(ctx context.Context, id int64, cutoff time.Time) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM deployment_retry_state WHERE deployment_id IN (SELECT id FROM deployments WHERE id=? AND status='running' AND updated_at<?);`, id, timestamp(cutoff))
	return err
}

// AgentsWithWork returns the agents that have open tasks or may hold something of a deployment.
func (s *Store) AgentsWithWork(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT agent_id FROM tasks WHERE `+isActive+` UNION SELECT assigned_agent_id FROM deployments WHERE assigned_agent_id!='' AND (status='running' OR agent_state!='');`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var agents []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		agents = append(agents, id)
	}
	return agents, rows.Err()
}

// RecoverAgentTasks ends the tasks that an agent had started and no longer works on, because it restarted or never received them.
func (s *Store) RecoverAgentTasks(ctx context.Context, agentID string) ([]Deployment, error) {
	return s.abortTasks(ctx, "the agent restarted during this task", `agent_id=? AND status='in_progress'`, agentID)
}

// ExpireTasks ends the tasks without a sign of life since the cutoff. A task that waits behind others on a live agent is not affected.
func (s *Store) ExpireTasks(ctx context.Context, cutoff time.Time) ([]Deployment, error) {
	limit := timestamp(cutoff)
	return s.abortTasks(ctx, "task lease expired", `updated_at<? AND (status='in_progress' OR (status='pending' AND NOT `+isStop+` AND agent_id IN (SELECT id FROM agents WHERE last_seen<?)))`, limit, limit)
}

func (s *Store) abortTasks(ctx context.Context, reason string, condition string, args ...any) ([]Deployment, error) {
	// Agents poll all the time, so do not take the write lock for nothing.
	var found bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE `+condition+`);`, args...).Scan(&found); err != nil || !found { // #nosec G202 -- both callers pass constant conditions.
		return nil, err
	}
	return s.transition(ctx, func(t *transition) error {
		tasks, err := t.tasks(`SELECT * FROM tasks WHERE `+condition+` ORDER BY id;`, args...)
		if err != nil {
			return err
		}
		for _, task := range tasks {
			if err := t.abort(task, reason); err != nil {
				return err
			}
		}
		return nil
	})
}

// ForgetAgent ends all work and all apps of an agent that the operator removed. Nobody can confirm its stops any more, so they count as done.
func (s *Store) ForgetAgent(ctx context.Context, agentID string) ([]Deployment, error) {
	return s.transition(ctx, func(t *transition) error {
		tasks, err := t.tasks(`SELECT * FROM tasks WHERE agent_id=? AND `+isActive+` AND NOT `+isStop+` ORDER BY id;`, agentID)
		if err != nil {
			return err
		}
		for _, task := range tasks {
			if err := t.abort(task, "the agent was removed"); err != nil {
				return err
			}
		}
		running, err := t.deployments(`SELECT * FROM deployments WHERE assigned_agent_id=? AND status='running';`, agentID)
		if err != nil {
			return err
		}
		for i := range running {
			if err := t.fail(&running[i], "the agent was removed", true); err != nil {
				return err
			}
		}
		left, err := t.deployments(`SELECT * FROM deployments WHERE assigned_agent_id=? AND agent_state!='' AND status IN ('stopping', 'stopped', 'failed');`, agentID)
		if err != nil {
			return err
		}
		for i := range left {
			if err := t.clean(&left[i], agentID); err != nil {
				return err
			}
		}
		return t.exec(`UPDATE tasks SET status='failed', completed_at=?, updated_at=? WHERE agent_id=? AND `+isActive+`;`, t.now, t.now, agentID)
	})
}

// QueueMissingStops queues a stop for every ended deployment that may still have something on its agent, unless one is waiting or was tried after the cutoff.
func (s *Store) QueueMissingStops(ctx context.Context, cutoff time.Time) error {
	_, err := s.transition(ctx, func(t *transition) error {
		left, err := t.deployments(`
SELECT * FROM deployments d
WHERE agent_state!='' AND assigned_agent_id!='' AND status IN ('stopping', 'stopped', 'failed')
  AND NOT EXISTS (SELECT 1 FROM tasks WHERE deployment_id=d.id AND `+isStop+` AND (completed_at='' OR completed_at>?));
`, timestamp(cutoff))
		if err != nil {
			return err
		}
		for _, d := range left {
			if err := t.addTask(d, "run", stopPayload); err != nil {
				return err
			}
		}
		return nil
	})
	return err
}

func taskIsStop(task Task) bool {
	return task.Action() == "stop"
}

func retryDelay(attempts int) time.Duration {
	delay := retryBaseDelay
	for i := 1; i < attempts && delay < retryMaxDelay; i++ {
		delay *= 2
	}
	return min(delay, retryMaxDelay)
}
