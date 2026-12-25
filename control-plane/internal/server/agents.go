package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"forge/control-plane/internal/config"
	"forge/control-plane/internal/forgeyaml"
	"forge/control-plane/internal/store"
)

// The launcher accepts requests of at most 128 KiB, and JSON escapes make values longer.
const (
	maxSecretBytes = 32 << 10
	maxEnvBytes    = 64 << 10
)

// authorizeAgent returns the agent that owns the request's token. The token is the only proof of identity; IDs in paths and bodies are checked against it.
func (s *Server) authorizeAgent(w http.ResponseWriter, r *http.Request) (config.Agent, bool) {
	agent, ok := s.cfg.AgentByToken(bearerToken(r))
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid agent token"})
	}
	return agent, ok
}

func writeAgentMismatch(w http.ResponseWriter) {
	writeJSON(w, http.StatusForbidden, map[string]string{"error": "this token belongs to another agent id"})
}

// limitToEnrolment replaces the address with the enrolled one and caps the reported capacity. A capacity of zero or less would count as unlimited, so it becomes the enrolled maximum.
func limitToEnrolment(agent store.Agent, enrolled config.Agent) store.Agent {
	agent.Address = enrolled.Address
	if agent.CPUCapacity <= 0 || agent.CPUCapacity > enrolled.CPUCapacity {
		agent.CPUCapacity = enrolled.CPUCapacity
	}
	if agent.MemoryCapacity <= 0 || agent.MemoryCapacity > enrolled.MemoryCapacity {
		agent.MemoryCapacity = enrolled.MemoryCapacity
	}
	agent.CPUUsed = max(agent.CPUUsed, 0)
	agent.MemoryUsed = max(agent.MemoryUsed, 0)
	return agent
}

// enrolledAgent reads an agent's state. An agent that was removed from the registry counts as missing.
func (s *Server) enrolledAgent(ctx context.Context, id string) (store.Agent, bool, error) {
	enrolled, ok := s.cfg.AgentByID(id)
	if !ok {
		return store.Agent{}, false, nil
	}
	agent, ok, err := s.store.GetAgent(ctx, id)
	if err != nil || !ok {
		return store.Agent{}, false, err
	}
	return limitToEnrolment(agent, enrolled), true, nil
}

// eligibleAgents keeps the enrolled agents that may run this app. The admin app holds the admin token, so it only goes to agents the operator chose for it.
func (s *Server) eligibleAgents(agents []store.Agent, appName string) []store.Agent {
	eligible := make([]store.Agent, 0, len(agents))
	for _, agent := range agents {
		enrolled, ok := s.cfg.AgentByID(agent.ID)
		if !ok || (appName == s.cfg.AdminAppName && !enrolled.AdminApp) {
			continue
		}
		eligible = append(eligible, limitToEnrolment(agent, enrolled))
	}
	return eligible
}

// agentsWithData leaves only the worker that holds the data of an app. Without it the app waits, and the reason is shown, because it must not start with empty data somewhere else.
func (s *Server) agentsWithData(ctx context.Context, agents []store.Agent, deployment store.Deployment) ([]store.Agent, error) {
	data, found, err := s.store.AppData(ctx, deployment.AppName)
	if err != nil || !found {
		return agents, err
	}
	for _, agent := range agents {
		if agent.ID == data.AgentID {
			return []store.Agent{agent}, nil
		}
	}
	return nil, s.store.SetDeploymentHealthObservation(ctx, deployment.ID, "unhealthy", fmt.Sprintf("waiting for the worker %s, which has the data of this app", data.AgentID))
}

// claimedPayload turns the stored payload into the one sent to the agent. Only a task that starts an app receives secrets.
func (s *Server) claimedPayload(ctx context.Context, task *store.Task) (map[string]interface{}, error) {
	if task.Action() == "stop" {
		return s.stopPayload(ctx, task)
	}
	var payload map[string]interface{}
	if err := json.Unmarshal([]byte(task.PayloadJSON), &payload); err != nil {
		return nil, err
	}
	env, size := make(map[string]string), 0
	if task.Type == "run" {
		appName, _ := payload["app_name"].(string)
		keys, _ := payload["env_keys"].([]interface{})
		for _, item := range keys {
			key, _ := item.(string)
			secret, ok, err := s.store.GetSecret(ctx, appName, key)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			value, err := s.vault.Decrypt(secret.Nonce, secret.Ciphertext, appName+":"+key)
			if err != nil {
				return nil, fmt.Errorf("secret %q of app %q: %w", key, appName, err)
			}
			if size += len(key) + len(value); size > maxEnvBytes {
				return nil, fmt.Errorf("the secrets of app %q exceed %d KiB together", appName, maxEnvBytes>>10)
			}
			env[key] = value
		}
	}
	if wanted, _ := payload["data"].(bool); wanted {
		appName, _ := payload["app_name"].(string)
		data, found, err := s.store.AppData(ctx, appName)
		if err != nil {
			return nil, err
		}
		if !found || data.AgentID != task.AgentID {
			return nil, fmt.Errorf("the data of app %q is not on this worker", appName)
		}
		payload["volume"], payload["new_volume"] = data.Volume, !data.Used
	}
	delete(payload, "data")
	delete(payload, "env_keys")
	payload["env"] = env
	return payload, nil
}

// stopPayload builds a stop from the deployment alone, so that nothing in its manifest can keep it from being stopped.
func (s *Server) stopPayload(ctx context.Context, task *store.Task) (map[string]interface{}, error) {
	deployment, ok, err := s.store.GetDeployment(ctx, task.DeploymentID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("deployment %d not found", task.DeploymentID)
	}
	payload, err := s.taskPayload(ctx, deployment, forgeyaml.Config{})
	if err != nil {
		return nil, err
	}
	delete(payload, "data")
	delete(payload, "env_keys")
	payload["action"] = "stop"
	payload["build_commands"] = []string{}
	payload["env"] = map[string]string{}
	// The agent requires these fields in every task.
	payload["health"] = map[string]interface{}{"path": "/", "interval_ms": 1, "timeout_ms": 1, "retries": 1}
	return payload, nil
}
