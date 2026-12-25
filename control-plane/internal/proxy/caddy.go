package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
)

// routePrefix marks the routes that Forge owns.
const routePrefix = "forge-"

type Caddy struct {
	adminURL string
	client   *http.Client
	mu       sync.Mutex
}

// NewCaddy returns a client for Caddy's local Admin API. An empty URL keeps the
// proxy layer disabled, which is useful for tests and local control-plane work.
func NewCaddy(adminURL string) *Caddy {
	return &Caddy{
		adminURL: strings.TrimRight(adminURL, "/"),
		client: &http.Client{
			Timeout: 5 * time.Second,
		},
	}
}

func (c *Caddy) Enabled() bool {
	return c != nil && c.adminURL != ""
}

// Route sends the requests for some hosts to an app.
type Route struct {
	App   string
	Hosts []string
	Dial  string
}

// Sync makes the routes in Caddy match the wanted ones and leaves every route that Forge did not create. It loads a new configuration only if something differs, for example after Caddy restarted. The wanted routes are read under the lock, so that a slow call cannot put back an old route.
func (c *Caddy) Sync(ctx context.Context, wanted func(context.Context) ([]Route, error)) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	routes, err := wanted(ctx)
	if err != nil || !c.Enabled() {
		return err
	}
	cfg, err := c.fetchConfig(ctx)
	if err != nil {
		return err
	}
	server := appServer(cfg)
	current, _ := server["routes"].([]interface{})
	next := make([]interface{}, 0, len(current)+len(routes))
	for _, route := range routes {
		next = append(next, appRoute(route))
	}
	for _, route := range current {
		if m, ok := route.(map[string]interface{}); ok {
			if id, _ := m["@id"].(string); strings.HasPrefix(id, routePrefix) {
				continue
			}
		}
		next = append(next, route)
	}
	if len(current) == len(next) && (len(next) == 0 || reflect.DeepEqual(current, next)) {
		return nil
	}
	server["routes"] = next
	return c.putConfig(ctx, cfg)
}

func appRoute(route Route) map[string]interface{} {
	hosts := make([]interface{}, len(route.Hosts))
	for i, host := range route.Hosts {
		hosts[i] = host
	}
	return map[string]interface{}{
		"@id": routePrefix + route.App,
		"match": []interface{}{
			map[string]interface{}{"host": hosts},
		},
		"handle": []interface{}{
			map[string]interface{}{
				"handler": "reverse_proxy",
				"upstreams": []interface{}{
					map[string]interface{}{"dial": route.Dial},
				},
			},
		},
		"terminal": true,
	}
}

func (c *Caddy) fetchConfig(ctx context.Context) (map[string]interface{}, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.adminURL+"/config/", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return baseConfig(), nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("caddy GET /config returned %s", resp.Status)
	}
	var cfg map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&cfg); err != nil {
		return nil, err
	}
	if cfg == nil {
		cfg = baseConfig()
	}
	return cfg, nil
}

func (c *Caddy) putConfig(ctx context.Context, cfg map[string]interface{}) error {
	body, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.adminURL+"/load", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Caddy explains why it refused a configuration.
		reason, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("caddy POST /load returned %s: %s", resp.Status, strings.TrimSpace(string(reason)))
	}
	return nil
}

func baseConfig() map[string]interface{} {
	return map[string]interface{}{
		"apps": map[string]interface{}{
			"http": map[string]interface{}{
				"servers": map[string]interface{}{
					"srv0": map[string]interface{}{
						"listen": []interface{}{":80"},
						"routes": []interface{}{},
					},
				},
			},
		},
	}
}

// appServer returns the server that gets the routes of the apps: the one for HTTPS. Caddy numbers the servers of a Caddyfile by their addresses, so another site can change their names. Without HTTPS it is the first one.
func appServer(cfg map[string]interface{}) map[string]interface{} {
	httpApp := ensureMap(ensureMap(cfg, "apps"), "http")
	servers := ensureMap(httpApp, "servers")
	port := ":443"
	if custom, ok := httpApp["https_port"].(float64); ok {
		port = fmt.Sprintf(":%.0f", custom)
	}
	for _, name := range slices.Sorted(maps.Keys(servers)) {
		server, _ := servers[name].(map[string]interface{})
		listen, _ := server["listen"].([]interface{})
		for _, address := range listen {
			if text, _ := address.(string); strings.HasSuffix(text, port) {
				return server
			}
		}
	}
	server := ensureMap(servers, "srv0")
	if _, ok := server["listen"]; !ok {
		server["listen"] = []interface{}{":80"}
	}
	return server
}

func ensureMap(parent map[string]interface{}, key string) map[string]interface{} {
	if child, ok := parent[key].(map[string]interface{}); ok {
		return child
	}
	child := map[string]interface{}{}
	parent[key] = child
	return child
}
