package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var validAgents = `[{"id":"worker-1","token_sha256":"` + HashAgentToken("agent-token") + `","address":"10.0.0.5","cpu":2,"memory_bytes":1073741824,"admin_app":true}]`

func writeAgents(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agents.json")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAgentsAreFoundByTokenAndID(t *testing.T) {
	agents, err := parseAgents([]byte(validAgents))
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Agents: agents}
	if agent, ok := cfg.AgentByToken("agent-token"); !ok || agent.ID != "worker-1" {
		t.Fatalf("token lookup returned %+v, %v", agent, ok)
	}
	for _, token := range []string{"", "other", agents[0].TokenSHA256} {
		if _, ok := cfg.AgentByToken(token); ok {
			t.Fatalf("token %q was accepted", token)
		}
	}
	if _, ok := cfg.AgentByID("worker-2"); ok {
		t.Fatal("an unknown id was found")
	}
}

func TestParseAgentsRejectsUnsafeEntries(t *testing.T) {
	replace := func(old, new string) string { return strings.Replace(validAgents, old, new, 1) }
	second := strings.TrimPrefix(replace("worker-1", "worker-2"), "[")
	tests := map[string]string{
		"empty list":         `[]`,
		"not a list":         `{}`,
		"trailing data":      validAgents + "x",
		"unknown field":      replace(`"admin_app"`, `"admin"`),
		"empty id":           replace("worker-1", ""),
		"path in id":         replace("worker-1", "../x"),
		"plain token":        replace(HashAgentToken("agent-token"), "agent-token"),
		"empty token digest": replace(HashAgentToken("agent-token"), HashAgentToken("")),
		"zero cpu":           replace(`"cpu":2`, `"cpu":0`),
		"no memory":          replace(`"memory_bytes":1073741824,`, ""),
		"shared token":       strings.TrimSuffix(validAgents, "]") + "," + strings.Replace(second, "10.0.0.5", "10.0.0.6", 1),
		"shared address":     strings.TrimSuffix(validAgents, "]") + "," + strings.Replace(second, HashAgentToken("agent-token"), HashAgentToken("b"), 1),
	}
	for _, address := range []string{"", "worker.internal", "{env.CF_API_TOKEN}", "10.0.0.5:80", "127.0.0.1", "::1", "::ffff:127.0.0.1", "0.0.0.0", "::", "169.254.169.254", "fe80::1", "fd00::1%eth0", "fd00::5", "224.0.0.1", "255.255.255.255"} {
		tests["address "+address] = replace("10.0.0.5", address)
	}
	for name, content := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := parseAgents([]byte(content)); err == nil {
				t.Fatalf("accepted %s", content)
			}
		})
	}
}

func TestAdminAppNeedsAnAgentThatMayRunIt(t *testing.T) {
	setValidEnv(t)
	t.Setenv("FORGE_ADMIN_APP_REPO", "example/admin")
	t.Setenv("FORGE_AGENTS_FILE", writeAgents(t, strings.Replace(validAgents, "true", "false", 1)))
	if _, err := FromEnv(); err == nil || !strings.Contains(err.Error(), "admin_app") {
		t.Fatalf("expected an admin_app error, got %v", err)
	}
}
