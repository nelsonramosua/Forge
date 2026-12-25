package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode"
)

// maxAnswer is more than the largest page of output that the control plane sends.
const maxAnswer = 64 << 20

// client talks to the admin API.
type client struct {
	base  string
	token string
	http  *http.Client
}

type deployment struct {
	ID           int64     `json:"id"`
	App          string    `json:"app_name"`
	Commit       string    `json:"commit_sha"`
	Branch       string    `json:"branch"`
	Status       string    `json:"status"`
	Worker       string    `json:"assigned_agent_id"`
	Host         string    `json:"host"`
	ActiveID     int64     `json:"active_deployment_id"`
	ActiveStatus string    `json:"active_status"`
	Health       string    `json:"health_status"`
	HealthReason string    `json:"health_reason"`
	Created      time.Time `json:"created_at"`
}

func newClient(getenv func(string) string) (*client, error) {
	base, err := url.Parse(strings.TrimRight(getenv("FORGE_URL"), "/"))
	if err != nil || base.Host == "" || base.User != nil || base.RawQuery != "" || (base.Scheme != "https" && base.Scheme != "http") {
		return nil, errors.New("FORGE_URL must be the address of the control plane, such as https://forge.example.com")
	}
	if base.Scheme == "http" && !loopback(base.Hostname()) {
		return nil, errors.New("FORGE_URL must use https, because the admin token would be readable on the way")
	}
	token := getenv("FORGE_ADMIN_TOKEN")
	if file := getenv("FORGE_ADMIN_TOKEN_FILE"); token == "" && file != "" {
		content, err := os.ReadFile(file) // #nosec G304 G703 -- the user names their own file.
		if err != nil {
			return nil, err
		}
		token = strings.TrimSpace(string(content))
	}
	if token == "" {
		return nil, errors.New("set FORGE_ADMIN_TOKEN or FORGE_ADMIN_TOKEN_FILE")
	}
	return &client{base: base.String(), token: token, http: &http.Client{
		// Long enough for the control plane to clone a repository.
		Timeout: 3 * time.Minute,
		// A redirect could send the token elsewhere.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

// call sends a request and decodes the answer into result, unless that is nil.
func (c *client) call(ctx context.Context, method string, path string, body any, result any) error {
	var content io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		content = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.base+path, content)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := c.http.Do(request) // #nosec G704 -- the user chooses the address of their own control plane.
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(response.Body, maxAnswer))
	if err != nil {
		return err
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		var failure struct {
			Error string `json:"error"`
		}
		switch {
		case response.StatusCode == http.StatusUnauthorized:
			return errors.New("the control plane does not accept the admin token")
		case json.Unmarshal(answer, &failure) == nil && failure.Error != "":
			return errors.New(failure.Error)
		case response.StatusCode == http.StatusNotFound:
			return errors.New("not found")
		}
		return fmt.Errorf("the control plane answered %s", response.Status)
	}
	if result == nil {
		return nil
	}
	if err := json.Unmarshal(answer, result); err != nil {
		return errors.New("the answer is not from a Forge control plane; check FORGE_URL")
	}
	return nil
}

func (c *client) apps(ctx context.Context) ([]deployment, error) {
	var apps []deployment
	err := c.call(ctx, "GET", "/api/v1/apps", nil, &apps)
	return apps, err
}

// deployment finds one of the recent deployments.
func (c *client) deployment(ctx context.Context, id int64) (deployment, error) {
	var found []deployment
	if err := c.call(ctx, "GET", "/api/v1/deployments", nil, &found); err != nil {
		return deployment{}, err
	}
	for _, item := range found {
		if item.ID == id {
			return item, nil
		}
	}
	return deployment{}, fmt.Errorf("deployment %d is not among the recent ones", id)
}

// output shows the stored output of a deployment piece by piece.
type output struct {
	command    *command
	deployment int64
	page       int
	shown      int
}

// show prints everything stored since the last call.
func (o *output) show(ctx context.Context) error {
	const size = 500
	for {
		var answer struct {
			Events []struct {
				Level   string `json:"level"`
				Message string `json:"message"`
			} `json:"events"`
		}
		if err := o.command.api.call(ctx, "GET", fmt.Sprintf("/api/v1/deployments/%d/logs?page=%d&limit=%d", o.deployment, o.page+1, size), nil, &answer); err != nil {
			return err
		}
		for _, event := range answer.Events[min(o.shown, len(answer.Events)):] {
			if _, err := io.WriteString(o.command.out, strings.TrimSuffix(printable(event.Message), "\n")+"\n"); err != nil {
				return err
			}
		}
		o.shown = max(o.shown, len(answer.Events))
		if len(answer.Events) < size {
			return nil
		}
		o.page, o.shown = o.page+1, 0
	}
}

// printable replaces control characters. Apps choose their output, and it must not be able to control the terminal.
func printable(text string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if r == '\r' {
			return -1
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			return '\uFFFD'
		}
		return r
	}, text)
}
