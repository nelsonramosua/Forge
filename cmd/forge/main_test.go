package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const token = "FAKE-admin-token"

// fake is a control plane that records requests and gives prepared answers.
type fake struct {
	*httptest.Server
	requests []string
	answers  map[string]func() string
}

func newFake(t *testing.T, answers map[string]func() string) *fake {
	t.Helper()
	server := &fake{answers: answers}
	server.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		line := r.Method + " " + r.URL.RequestURI()
		if body != nil {
			line += fmt.Sprintf(" %v", body)
		}
		server.requests = append(server.requests, line)
		answer, ok := server.answers[r.Method+" "+r.URL.RequestURI()]
		if !ok {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"no answer prepared"}`))
			return
		}
		_, _ = w.Write([]byte(answer()))
	}))
	t.Cleanup(server.Close)
	return server
}

func (f *fake) run(input string, args ...string) (string, error) {
	environment := map[string]string{"FORGE_URL": f.URL, "FORGE_ADMIN_TOKEN": token}
	var out strings.Builder
	err := run(context.Background(), args, func(key string) string { return environment[key] }, strings.NewReader(input), &out)
	return out.String(), err
}

func always(answer string) func() string {
	return func() string { return answer }
}

func TestSecretsComeFromStandardInput(t *testing.T) {
	server := newFake(t, map[string]func() string{"PUT /api/v1/apps/shop/secrets/API_KEY": always(`{}`)})
	out, err := server.run("FAKE value\n", "secrets", "set", "shop", "API_KEY", "--repo", "me/shop")
	if err != nil || strings.Contains(out, "FAKE value") {
		t.Fatalf("out %q, err %v", out, err)
	}
	if want := "PUT /api/v1/apps/shop/secrets/API_KEY map[repo:me/shop value:FAKE value]"; server.requests[0] != want {
		t.Fatalf("got %q, want %q", server.requests[0], want)
	}
	if _, err := server.run("\n", "secrets", "set", "shop", "API_KEY"); err == nil || len(server.requests) != 1 {
		t.Fatalf("an empty secret was sent: %v", err)
	}
}

func TestDeployShowsOutputUntilTheAppRuns(t *testing.T) {
	pollInterval = time.Millisecond
	round := 0
	server := newFake(t, map[string]func() string{
		"POST /api/v1/deployments": always(`{"id":7,"app_name":"shop","commit_sha":"0123456789abcdef"}`),
		"GET /api/v1/deployments": func() string {
			round++
			return fmt.Sprintf(`[{"id":7,"app_name":"shop","host":"shop.example.test","status":%q}]`, []string{"building", "deploying", "running"}[min(round, 3)-1])
		},
		"GET /api/v1/deployments/7/logs?page=1&limit=500": func() string {
			return []string{`{"events":[{"message":"one"}]}`, `{"events":[{"message":"one"},{"message":"two\n"}]}`, `{"events":[{"message":"one"},{"message":"two\n"},{"message":"three"}]}`}[min(round, 3)-1]
		},
	})
	out, err := server.run("", "deploy", "me/shop")
	if want := "deployment 7 of shop at 0123456\none\ntwo\nthree\nshop is running at shop.example.test\n"; err != nil || out != want {
		t.Fatalf("got %q, want %q, err %v", out, want, err)
	}
	if want := "POST /api/v1/deployments map[branch:main commit_sha: repo:me/shop]"; server.requests[0] != want {
		t.Fatalf("got %q", server.requests[0])
	}
	server.answers["GET /api/v1/deployments"] = always(`[{"id":7,"status":"failed"}]`)
	if _, err := server.run("", "deploy", "me/shop"); err == nil || !strings.Contains(err.Error(), "failed") {
		t.Fatalf("a failed deployment gave %v", err)
	}
}

func TestLogsReadEveryPage(t *testing.T) {
	page := func(from int, count int) func() string {
		events := make([]string, count)
		for i := range events {
			events[i] = `{"message":"` + strconv.Itoa(from+i) + `"}`
		}
		return always(`{"events":[` + strings.Join(events, ",") + `]}`)
	}
	server := newFake(t, map[string]func() string{
		"GET /api/v1/apps": always(`[{"id":9,"app_name":"shop"}]`),
		"GET /api/v1/deployments/9/logs?page=1&limit=500": page(0, 500),
		"GET /api/v1/deployments/9/logs?page=2&limit=500": page(500, 3),
	})
	out, err := server.run("", "logs", "shop")
	if lines := strings.Fields(out); err != nil || len(lines) != 503 || lines[502] != "502" {
		t.Fatalf("%d lines, err %v", len(lines), err)
	}
	if _, err := server.run("", "logs", "other"); err == nil {
		t.Fatal("an unknown app was accepted")
	}
}

func TestStopEndsTheNewestAndTheServingVersion(t *testing.T) {
	server := newFake(t, map[string]func() string{
		"GET /api/v1/apps":              always(`[{"id":9,"app_name":"shop","status":"failed","active_deployment_id":4,"active_status":"running"}]`),
		"DELETE /api/v1/deployments/9":  always(`{"status":"stopped"}`),
		"DELETE /api/v1/deployments/4":  always(`{"status":"stopping"}`),
		"DELETE /api/v1/deployments/12": always(`{"status":"stopping"}`),
	})
	if _, err := server.run("", "stop", "shop"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(server.requests[1:], ", "); got != "DELETE /api/v1/deployments/9, DELETE /api/v1/deployments/4" {
		t.Fatal(got)
	}
	if out, err := server.run("", "stop", "12"); err != nil || out != "deployment 12 is stopping\n" {
		t.Fatalf("%q %v", out, err)
	}
}

func TestDataForgetNeedsItsOwnWord(t *testing.T) {
	answer := always(`{"worker":"worker-1","directory":"shop/42"}`)
	server := newFake(t, map[string]func() string{"GET /api/v1/apps/shop/data": answer, "DELETE /api/v1/apps/shop/data": answer})
	if out, err := server.run("", "data", "shop"); err != nil || out != "/var/lib/forge-data/shop/42 on worker-1\n" {
		t.Fatalf("%q %v", out, err)
	}
	if out, err := server.run("", "data", "forget", "shop"); err != nil || !strings.Contains(out, "shop/42 on worker-1") {
		t.Fatalf("%q %v", out, err)
	}
	if _, err := server.run("", "data", "remove", "shop"); !errors.Is(err, errUsage) || len(server.requests) != 2 {
		t.Fatalf("%v, %v", err, server.requests)
	}
}

func TestDomains(t *testing.T) {
	answer := always(`{"app":"shop","domains":["example.org","www.example.org"]}`)
	server := newFake(t, map[string]func() string{"GET /api/v1/apps/shop/domains": answer, "PUT /api/v1/apps/shop/domains/example.org": answer, "DELETE /api/v1/apps/shop/domains/example.org": answer})
	if out, err := server.run("", "domains", "shop"); err != nil || out != "example.org\nwww.example.org\n" {
		t.Fatalf("%q %v", out, err)
	}
	for _, word := range []string{"add", "rm"} {
		if out, err := server.run("", "domains", word, "shop", "example.org"); err != nil || !strings.HasPrefix(out, "example.org ") {
			t.Fatalf("%s: %q %v", word, out, err)
		}
	}
	if _, err := server.run("", "domains", "shop", "example.org"); !errors.Is(err, errUsage) || len(server.requests) != 3 {
		t.Fatalf("%v, %v", err, server.requests)
	}
}

func TestReposAreListed(t *testing.T) {
	server := newFake(t, map[string]func() string{"GET /api/v1/repos": always(`{"repos":[{"repo":"me/shop","source":"admin","has_credential":true}]}`)})
	if out, err := server.run("", "repos"); err != nil || !strings.Contains(out, "me/shop     admin   yes") {
		t.Fatalf("%q %v", out, err)
	}
}

func TestOutputCannotControlTheTerminal(t *testing.T) {
	if got := printable("a\x1b[2J\x9b\u202eb\r\n\tc\x00"); got != "a\uFFFD[2J\uFFFD\uFFFDb\n\tc\uFFFD" {
		t.Fatalf("%q", got)
	}
}

func TestTokenStaysPrivate(t *testing.T) {
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for address, ok := range map[string]bool{
		"https://forge.example.test": true, "http://127.0.0.1:8080": true, "http://localhost:8080/": true, "http://[::1]:8080": true,
		"http://forge.example.test": false, "http://10.0.0.5:8080": false, "http://127.0.0.1.example.test": false, "https://me:pw@forge.example.test": false, "forge.example.test": false, "": false,
	} {
		environment := map[string]string{"FORGE_URL": address, "FORGE_ADMIN_TOKEN_FILE": file}
		api, err := newClient(func(key string) string { return environment[key] })
		if (err == nil) != ok || (ok && api.token != token) {
			t.Errorf("%q: %v", address, err)
		}
	}
	reached := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer other.Close()
	redirect := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer redirect.Close()
	if _, err := (&fake{Server: redirect}).run("", "apps"); err == nil || reached {
		t.Fatalf("the redirect was followed: %v", err)
	}
}

func TestWrongArguments(t *testing.T) {
	server := newFake(t, nil)
	for _, args := range [][]string{{}, {"unknown"}, {"deploy"}, {"apps", "x"}, {"logs"}, {"logs", "a", "b"}, {"secrets", "set", "shop"}, {"secrets", "get", "shop", "KEY"}, {"repos", "add"}, {"deploy", "me/shop", "--unknown"}} {
		if _, err := server.run("", args...); !errors.Is(err, errUsage) {
			t.Errorf("%v: %v", args, err)
		}
	}
	for _, args := range [][]string{{"webhook-secret", "shop"}, {"rollback", "shop"}} {
		if _, err := server.run("", args...); err == nil {
			t.Errorf("%v was accepted", args)
		}
	}
	if len(server.requests) != 0 {
		t.Fatalf("requests were sent: %v", server.requests)
	}
	if _, err := server.run("", "retry", "3"); err == nil || err.Error() != "no answer prepared" {
		t.Fatalf("the reason was lost: %v", err)
	}
}
