package config

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"os"
	"strings"
)

// Agent is one enrolled worker. The operator writes this record; nothing the worker says about itself can change its ID, address, maximum capacity or access to the admin app.
type Agent struct {
	ID             string  `json:"id"`
	TokenSHA256    string  `json:"token_sha256"`
	Address        string  `json:"address"`
	CPUCapacity    float64 `json:"cpu"`
	MemoryCapacity int64   `json:"memory_bytes"`
	AdminApp       bool    `json:"admin_app"`
}

// AgentByID returns the enrolled agent with this ID.
func (cfg Config) AgentByID(id string) (Agent, bool) {
	for _, agent := range cfg.Agents {
		if agent.ID == id {
			return agent, true
		}
	}
	return Agent{}, false
}

// AgentByToken returns the enrolled agent that owns this token. Every entry is compared, so the time taken does not tell which one matched.
func (cfg Config) AgentByToken(token string) (Agent, bool) {
	if token == "" {
		return Agent{}, false
	}
	digest := HashAgentToken(token)
	var found Agent
	ok := false
	for _, agent := range cfg.Agents {
		if subtle.ConstantTimeCompare([]byte(digest), []byte(agent.TokenSHA256)) == 1 {
			found, ok = agent, true
		}
	}
	return found, ok
}

// HashAgentToken returns the form in which the registry stores a token. Tokens are long random values, so a plain hash is enough.
func HashAgentToken(token string) string {
	digest := sha256.Sum256([]byte(token))
	return hex.EncodeToString(digest[:])
}

func loadAgents(path string) ([]Agent, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("FORGE_AGENTS_FILE is required")
	}
	data, err := os.ReadFile(path) // #nosec G304 G703 -- the operator chooses this path.
	if err != nil {
		return nil, fmt.Errorf("FORGE_AGENTS_FILE: %w", err)
	}
	agents, err := parseAgents(data)
	if err != nil {
		return nil, fmt.Errorf("FORGE_AGENTS_FILE %s: %w", path, err)
	}
	return agents, nil
}

func parseAgents(data []byte) ([]Agent, error) {
	var agents []Agent
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&agents); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, fmt.Errorf("unexpected data after the agent list")
	}
	if len(agents) == 0 {
		return nil, fmt.Errorf("at least one agent is required")
	}
	ids, tokens, addresses := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for i := range agents {
		agent := &agents[i]
		if !isSafePathPart(agent.ID) {
			return nil, fmt.Errorf("agent %d has an invalid id %q", i+1, agent.ID)
		}
		agent.TokenSHA256 = strings.ToLower(agent.TokenSHA256)
		if raw, err := hex.DecodeString(agent.TokenSHA256); err != nil || len(raw) != sha256.Size {
			return nil, fmt.Errorf("agent %q: token_sha256 must be a SHA-256 digest in hex", agent.ID)
		}
		if agent.TokenSHA256 == HashAgentToken("") {
			return nil, fmt.Errorf("agent %q: token_sha256 is the digest of an empty token", agent.ID)
		}
		address, err := agentAddress(agent.Address)
		if err != nil {
			return nil, fmt.Errorf("agent %q: %w", agent.ID, err)
		}
		agent.Address = address
		if agent.CPUCapacity <= 0 || agent.MemoryCapacity <= 0 {
			return nil, fmt.Errorf("agent %q: cpu and memory_bytes must be positive", agent.ID)
		}
		if ids[agent.ID] || tokens[agent.TokenSHA256] || addresses[agent.Address] {
			return nil, fmt.Errorf("agent %q: id, token and address must be unique", agent.ID)
		}
		ids[agent.ID], tokens[agent.TokenSHA256], addresses[agent.Address] = true, true, true
	}
	return agents, nil
}

// agentAddress accepts only a literal IPv4 address of another machine, because apps have no IPv6. The address ends up in Caddy's upstream, where a name could be a placeholder and a loopback address would publish a private service of this host.
func agentAddress(value string) (string, error) {
	address, err := netip.ParseAddr(value)
	if err != nil || address.Zone() != "" {
		return "", fmt.Errorf("address %q must be a literal IP", value)
	}
	address = address.Unmap()
	if !address.Is4() {
		return "", fmt.Errorf("address %q must be IPv4", value)
	}
	if address.IsUnspecified() || address.IsLoopback() || address.IsMulticast() || address.IsLinkLocalUnicast() || address == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return "", fmt.Errorf("address %q is not the address of a worker", value)
	}
	return address.String(), nil
}
