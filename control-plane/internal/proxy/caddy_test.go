package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSyncWithRealCaddy needs a Caddy binary in FORGE_TEST_CADDY. It uses its own ports and files.
func TestSyncWithRealCaddy(t *testing.T) {
	binary := os.Getenv("FORGE_TEST_CADDY")
	if binary == "" {
		t.Skip("FORGE_TEST_CADDY is not set")
	}
	const admin, site = "127.0.0.1:22019", "http://127.0.0.1:22080"
	dir := t.TempDir()
	file := filepath.Join(dir, "Caddyfile")
	if err := os.WriteFile(file, []byte("{\n\tadmin "+admin+"\n\thttp_port 22080\n}\nhttp://:22080 {\n\trespond \"fallback\"\n}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	caddy := func(args ...string) *exec.Cmd {
		cmd := exec.CommandContext(context.Background(), binary, append(args, "--config", file)...) // #nosec G204 -- the person who runs the test chooses the binary.
		cmd.Env = []string{"HOME=" + dir, "XDG_DATA_HOME=" + dir, "XDG_CONFIG_HOME=" + dir}
		return cmd
	}
	server := caddy("run")
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server.Process.Kill(); _ = server.Wait() }()

	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "app") }))
	defer app.Close()
	get := func(host string) string {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, site, nil)
		req.Host = host
		for range 50 {
			if res, err := http.DefaultClient.Do(req); err == nil {
				body, _ := io.ReadAll(res.Body)
				_ = res.Body.Close()
				return string(body)
			}
			time.Sleep(100 * time.Millisecond)
		}
		return "unreachable"
	}
	expect := func(when string, want string) {
		t.Helper()
		if got := get("app.test"); got != want {
			t.Fatalf("%s: got %q, want %q", when, got, want)
		}
		if got := get("shop.example"); got != want {
			t.Fatalf("%s: the second host got %q, want %q", when, got, want)
		}
		if got := get("other.test"); got != "fallback" {
			t.Fatalf("%s: the route of the operator was changed: %q", when, got)
		}
	}
	client := NewCaddy("http://" + admin)
	routes := []Route{{App: "app", Hosts: []string{"app.test", "shop.example"}, Dial: strings.TrimPrefix(app.URL, "http://")}}
	sync := func() {
		t.Helper()
		if err := client.Sync(context.Background(), func(context.Context) ([]Route, error) { return routes, nil }); err != nil {
			t.Fatal(err)
		}
	}
	expect("before the first sync", "fallback")
	sync()
	expect("after a sync", "app")
	if out, err := caddy("reload", "--force").CombinedOutput(); err != nil {
		t.Fatalf("reload: %v %s", err, out)
	}
	expect("after a reload", "fallback")
	sync()
	expect("after the next sync", "app")
	routes = nil
	sync()
	expect("after the app stopped", "fallback")
}

func TestRoutesGoToTheServerForHTTPS(t *testing.T) {
	for _, test := range []struct{ name, config, want string }{
		{"the usual order", `{"apps":{"http":{"servers":{"srv0":{"listen":[":443"]},"srv1":{"listen":[":80"]}}}}}`, ":443"},
		{"another site comes first", `{"apps":{"http":{"servers":{"srv0":{"listen":[":3000"]},"srv1":{"listen":[":443"]},"srv2":{"listen":[":80"]}}}}}`, ":443"},
		{"other ports", `{"apps":{"http":{"https_port":8443,"servers":{"srv0":{"listen":[":8080"]},"srv1":{"listen":["127.0.0.1:8443"]}}}}}`, "127.0.0.1:8443"},
		{"no HTTPS", `{"apps":{"http":{"servers":{"srv0":{"listen":[":8080"]}}}}}`, ":8080"},
		{"nothing yet", `{}`, ":80"},
	} {
		var cfg map[string]interface{}
		if err := json.Unmarshal([]byte(test.config), &cfg); err != nil {
			t.Fatal(err)
		}
		if got := appServer(cfg)["listen"].([]interface{})[0]; got != test.want {
			t.Errorf("%s: the routes go to %s, want %s", test.name, got, test.want)
		}
	}
}

func TestSyncRemovesRoutesFromTheWrongServer(t *testing.T) {
	config := `{"apps":{"http":{"servers":{"srv0":{"listen":[":3000"],"routes":[{"@id":"forge-app"},{"handle":[]}]},"srv1":{"listen":[":443"]}}}}}`
	loads := 0
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			config, loads = string(body), loads+1
			return
		}
		_, _ = io.WriteString(w, config)
	}))
	defer admin.Close()
	client := NewCaddy(admin.URL)
	for range 2 {
		if err := client.Sync(context.Background(), func(context.Context) ([]Route, error) {
			return []Route{{App: "app", Hosts: []string{"app.test"}, Dial: "192.0.2.1:20000"}}, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Count(config, `"forge-app"`) != 1 || !strings.Contains(config, `"srv0":{"listen":[":3000"],"routes":[{"handle":[]}]}`) || loads != 1 {
		t.Fatalf("%d loads, last one %s", loads, config)
	}
}
