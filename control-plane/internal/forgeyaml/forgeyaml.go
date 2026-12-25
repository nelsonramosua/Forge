package forgeyaml

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Limits that the agent and the launcher also enforce. A manifest beyond them must fail here, not on a worker.
const (
	MaxBuildCommands = 32
	MaxCommandBytes  = 4096
	MaxEnv           = 64
	maxHealthPath    = 255
	maxHealthTime    = 10 * time.Minute
	// MaxHealthTimeout is short enough for the control plane to repeat the same check while the app runs.
	MaxHealthTimeout = 10 * time.Second
	minMemory        = 1 << 20
	maxMemory        = 1 << 40
)

type Config struct {
	Name      string         `json:"name" yaml:"name"`
	Runtime   string         `json:"runtime" yaml:"runtime"`
	Build     BuildConfig    `json:"build" yaml:"build"`
	Run       RunConfig      `json:"run" yaml:"run"`
	Resources ResourceConfig `json:"resources" yaml:"resources"`
	Health    HealthConfig   `json:"health" yaml:"health"`
	Env       []string       `json:"env" yaml:"env"`
	// Data gives the app a directory that outlives its deployments. Its path is in DATA_DIR.
	Data bool `json:"data" yaml:"data"`
}

type BuildConfig struct {
	Commands []string `json:"commands" yaml:"commands"`
}

type RunConfig struct {
	Command string `json:"command" yaml:"command"`
	Port    int    `json:"port" yaml:"port"`
}

type ResourceConfig struct {
	Memory      string  `json:"memory" yaml:"memory"`
	MemoryBytes int64   `json:"memory_bytes" yaml:"-"`
	CPU         float64 `json:"cpu" yaml:"cpu"`
}

type HealthConfig struct {
	Path     string `json:"path" yaml:"path"`
	Interval string `json:"interval" yaml:"interval"`
	Timeout  string `json:"timeout" yaml:"timeout"`
	Retries  int    `json:"retries" yaml:"retries"`
}

// Parse validates forge.yaml before a deployment reaches any worker. Unknown
// fields are rejected deliberately: a typo in the manifest should fail at the
// control plane instead of becoming a partially-created build task.
func Parse(data []byte) (Config, error) {
	cfg := Config{
		Health: HealthConfig{
			Path:     "/",
			Interval: "10s",
			Timeout:  "3s",
			Retries:  3,
		},
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("parse forge.yaml: %w", err)
	}
	return validate(cfg)
}

func validate(cfg Config) (Config, error) {
	cfg.Name = strings.TrimSpace(cfg.Name)
	cfg.Runtime = strings.TrimSpace(cfg.Runtime)
	cfg.Resources.Memory = strings.TrimSpace(cfg.Resources.Memory)
	cfg.Health.Path = strings.TrimSpace(cfg.Health.Path)
	cfg.Health.Interval = strings.TrimSpace(cfg.Health.Interval)
	cfg.Health.Timeout = strings.TrimSpace(cfg.Health.Timeout)

	if cfg.Name == "" {
		return Config{}, fmt.Errorf("name is required")
	}
	if !ValidName(cfg.Name) {
		return Config{}, fmt.Errorf("name must have 1 to 63 lowercase letters, digits or hyphens, and start and end with a letter or digit")
	}
	if cfg.Runtime == "" {
		return Config{}, fmt.Errorf("runtime is required")
	}
	if len(cfg.Build.Commands) == 0 {
		return Config{}, fmt.Errorf("build.commands must contain at least one command")
	}
	if len(cfg.Build.Commands) > MaxBuildCommands {
		return Config{}, fmt.Errorf("build.commands must not have more than %d commands", MaxBuildCommands)
	}
	for i, command := range cfg.Build.Commands {
		if err := validateCommand(fmt.Sprintf("build.commands[%d]", i), command); err != nil {
			return Config{}, err
		}
	}
	if err := validateCommand("run.command", cfg.Run.Command); err != nil {
		return Config{}, err
	}
	if cfg.Run.Port <= 0 || cfg.Run.Port > 65535 {
		return Config{}, fmt.Errorf("run.port must be between 1 and 65535")
	}
	if cfg.Run.Port < 1024 {
		return Config{}, fmt.Errorf("run.port must be 1024 or higher")
	}
	if cfg.Resources.Memory == "" {
		return Config{}, fmt.Errorf("resources.memory is required")
	}
	memoryBytes, err := ParseMemory(cfg.Resources.Memory)
	if err != nil {
		return Config{}, err
	}
	cfg.Resources.MemoryBytes = memoryBytes
	if !(cfg.Resources.CPU >= 0.01 && cfg.Resources.CPU <= 1024) {
		return Config{}, fmt.Errorf("resources.cpu must be between 0.01 and 1024")
	}
	if cfg.Health.Path == "" {
		cfg.Health.Path = "/"
	}
	if !strings.HasPrefix(cfg.Health.Path, "/") {
		return Config{}, fmt.Errorf("health.path must start with /")
	}
	if len(cfg.Health.Path) > maxHealthPath || strings.ContainsFunc(cfg.Health.Path, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return Config{}, fmt.Errorf("health.path must have at most %d printable ASCII characters and no spaces", maxHealthPath)
	}
	interval, err := healthDuration("health.interval", cfg.Health.Interval)
	if err != nil {
		return Config{}, err
	}
	timeout, err := healthDuration("health.timeout", cfg.Health.Timeout)
	if err != nil {
		return Config{}, err
	}
	if timeout > MaxHealthTimeout {
		return Config{}, fmt.Errorf("health.timeout must not be longer than %s", MaxHealthTimeout)
	}
	if cfg.Health.Retries <= 0 || cfg.Health.Retries > 1000 {
		return Config{}, fmt.Errorf("health.retries must be between 1 and 1000")
	}
	if total := time.Duration(cfg.Health.Retries) * (interval + timeout); total > maxHealthTime {
		return Config{}, fmt.Errorf("health checks could take %s, more than the maximum of %s", total, maxHealthTime)
	}
	if len(cfg.Env) > MaxEnv {
		return Config{}, fmt.Errorf("env must not have more than %d keys", MaxEnv)
	}
	for i, key := range cfg.Env {
		key = strings.TrimSpace(key)
		if key == "" {
			return Config{}, fmt.Errorf("env[%d] cannot be empty", i)
		}
		if !ValidEnvName(key) {
			return Config{}, fmt.Errorf("env[%d] must be a name of letters, digits and underscores, and not PORT, which Forge sets", i)
		}
		if cfg.Data && key == "DATA_DIR" {
			return Config{}, fmt.Errorf("env[%d] cannot be DATA_DIR, which Forge sets for an app with data", i)
		}
		cfg.Env[i] = key
	}
	return cfg, nil
}

func validateCommand(field string, command string) error {
	if strings.TrimSpace(command) == "" {
		return fmt.Errorf("%s is required", field)
	}
	if len(command) > MaxCommandBytes || strings.ContainsRune(command, 0) {
		return fmt.Errorf("%s must have at most %d bytes and no zero byte; move longer commands to a script", field, MaxCommandBytes)
	}
	return nil
}

func healthDuration(field string, value string) (time.Duration, error) {
	duration, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid duration %q", field, value)
	}
	if duration < 10*time.Millisecond || duration > time.Minute {
		return 0, fmt.Errorf("%s must be between 10ms and 1m", field)
	}
	return duration, nil
}

// ValidEnvName tells whether a secret can become an environment variable of an app.
func ValidEnvName(name string) bool {
	if name == "" || len(name) > 128 || name == "PORT" || (name[0] >= '0' && name[0] <= '9') {
		return false
	}
	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' {
			return false
		}
	}
	return true
}

// ValidName tells whether a name is a DNS label. The name is used as the app's subdomain without changes, so two names can never share a host.
func ValidName(name string) bool {
	if name == "" || len(name) > 63 || name[0] == '-' || name[len(name)-1] == '-' {
		return false
	}
	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}

// ParseMemory accepts the small human-facing unit set used in forge.yaml and
// normalizes it to bytes for cgroup memory.max.
func ParseMemory(value string) (int64, error) {
	value = strings.TrimSpace(strings.ToUpper(value))
	if value == "" {
		return 0, fmt.Errorf("memory cannot be empty")
	}
	multiplier := int64(1)
	switch {
	case strings.HasSuffix(value, "GI"):
		multiplier = 1024 * 1024 * 1024
		value = strings.TrimSuffix(value, "GI")
	case strings.HasSuffix(value, "G"):
		multiplier = 1024 * 1024 * 1024
		value = strings.TrimSuffix(value, "G")
	case strings.HasSuffix(value, "MI"):
		multiplier = 1024 * 1024
		value = strings.TrimSuffix(value, "MI")
	case strings.HasSuffix(value, "M"):
		multiplier = 1024 * 1024
		value = strings.TrimSuffix(value, "M")
	case strings.HasSuffix(value, "KI"):
		multiplier = 1024
		value = strings.TrimSuffix(value, "KI")
	case strings.HasSuffix(value, "K"):
		multiplier = 1024
		value = strings.TrimSuffix(value, "K")
	}
	number, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil {
		return 0, fmt.Errorf("invalid memory value")
	}
	if bytes := number * float64(multiplier); !(bytes >= minMemory && bytes <= maxMemory) {
		return 0, fmt.Errorf("memory must be between 1M and 1024G")
	}
	return int64(number * float64(multiplier)), nil
}
