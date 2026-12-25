package forgeyaml

import (
	"math"
	"strings"
	"testing"
)

func TestParseForgeYAML(t *testing.T) {
	input := []byte(`name: myapp
runtime: python3.11
build:
  commands:
    - pip install -r requirements.txt
    - python manage.py collectstatic --noinput
run:
  command: uvicorn app:main --host 0.0.0.0 --port $PORT
  port: 8000
resources:
  memory: 256M
  cpu: 0.5
health:
  path: /health
  interval: 10s
  timeout: 3s
  retries: 3
env:
  - DATABASE_URL
  - SECRET_KEY
`)
	cfg, err := Parse(input)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Name != "myapp" || cfg.Run.Port != 8000 || cfg.Resources.MemoryBytes != 256*1024*1024 {
		t.Fatalf("unexpected config: %+v", cfg)
	}
	if len(cfg.Build.Commands) != 2 || len(cfg.Env) != 2 {
		t.Fatalf("unexpected lists: %+v", cfg)
	}
}

func TestParseForgeYAMLRejectsUnknownFields(t *testing.T) {
	input := []byte(`name: myapp
runtime: python3.11
surprise: true
build:
  commands:
    - echo ok
run:
  command: python app.py
  port: 8000
resources:
  memory: 128M
  cpu: 0.2
`)
	if _, err := Parse(input); err == nil {
		t.Fatal("expected unknown field to be rejected")
	}
}

func TestParseForgeYAMLSupportsQuotedColons(t *testing.T) {
	input := []byte(`name: myapp
runtime: python3.11
build:
  commands:
    - "python -c 'print(\"a:b\")'"
run:
  command: "python -m http.server --bind 0.0.0.0 $PORT"
  port: 8000
resources:
  memory: "128M"
  cpu: 0.2
`)
	cfg, err := Parse(input)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Build.Commands[0] != `python -c 'print("a:b")'` {
		t.Fatalf("unexpected command %q", cfg.Build.Commands[0])
	}
}

func TestParseForgeYAMLRejectsInvalidHealthPath(t *testing.T) {
	input := []byte(`name: myapp
runtime: python3.11
build:
  commands:
    - echo ok
run:
  command: python app.py
  port: 8000
resources:
  memory: 128M
  cpu: 0.2
health:
  path: health
`)
	if _, err := Parse(input); err == nil {
		t.Fatal("expected invalid health path to be rejected")
	}
}

func TestValidName(t *testing.T) {
	for _, name := range []string{"a", "my-app", "app2", strings.Repeat("a", 63)} {
		if !ValidName(name) {
			t.Errorf("%q was rejected", name)
		}
	}
	for _, name := range []string{"", "-a", "a-", "My-App", "my_app", "a.b", "a b", "é", "../a", strings.Repeat("a", 64)} {
		if ValidName(name) {
			t.Errorf("%q was accepted", name)
		}
	}
}

func TestLimitsMatchTheWorker(t *testing.T) {
	valid := func() Config {
		return Config{
			Name: "app", Runtime: "x",
			Build:     BuildConfig{Commands: []string{"true"}},
			Run:       RunConfig{Command: "true", Port: 8000},
			Resources: ResourceConfig{Memory: "1M", CPU: 0.01},
			Health:    HealthConfig{Path: "/", Interval: "50s", Timeout: "10s", Retries: 10},
			Env:       []string{"_KEY1"},
		}
	}
	repeat := func(value string, count int) (out []string) {
		for range count {
			out = append(out, value)
		}
		return out
	}
	accepted := map[string]func(*Config){
		"minimum":        func(*Config) {},
		"most commands":  func(c *Config) { c.Build.Commands = repeat("true", MaxBuildCommands) },
		"longest":        func(c *Config) { c.Run.Command = strings.Repeat("a", MaxCommandBytes) },
		"own DATA_DIR":   func(c *Config) { c.Env = []string{"DATA_DIR"} },
		"most variables": func(c *Config) { c.Env = repeat("A", MaxEnv) },
	}
	rejected := map[string]func(*Config){
		"commands":        func(c *Config) { c.Build.Commands = repeat("true", MaxBuildCommands+1) },
		"build command":   func(c *Config) { c.Build.Commands = []string{strings.Repeat("a", MaxCommandBytes+1)} },
		"run command":     func(c *Config) { c.Run.Command = strings.Repeat("a", MaxCommandBytes+1) },
		"zero byte":       func(c *Config) { c.Run.Command = "a\x00b" },
		"variables":       func(c *Config) { c.Env = repeat("A", MaxEnv+1) },
		"variable name":   func(c *Config) { c.Env = []string{"A=B"} },
		"PORT":            func(c *Config) { c.Env = []string{"PORT"} },
		"DATA_DIR":        func(c *Config) { c.Data, c.Env = true, []string{"DATA_DIR"} },
		"path with break": func(c *Config) { c.Health.Path = "/\r\nX: y" },
		"path with space": func(c *Config) { c.Health.Path = "/a b" },
		"long path":       func(c *Config) { c.Health.Path = "/" + strings.Repeat("a", 255) },
		"interval":        func(c *Config) { c.Health.Interval = "-1s" },
		"zero timeout":    func(c *Config) { c.Health.Timeout = "0s" },
		"long timeout":    func(c *Config) { c.Health.Timeout = "11s" },
		"total time":      func(c *Config) { c.Health.Retries = 11 },
		"cpu":             func(c *Config) { c.Resources.CPU = 0.001 },
		"cpu nan":         func(c *Config) { c.Resources.CPU = math.NaN() },
		"memory nan":      func(c *Config) { c.Resources.Memory = "nan" },
		"memory inf":      func(c *Config) { c.Resources.Memory = "inf" },
		"small memory":    func(c *Config) { c.Resources.Memory = "1000K" },
	}
	for name, change := range accepted {
		config := valid()
		change(&config)
		if _, err := validate(config); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, change := range rejected {
		config := valid()
		change(&config)
		if _, err := validate(config); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
