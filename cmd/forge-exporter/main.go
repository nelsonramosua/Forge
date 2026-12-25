package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"time"
)

var (
	version   = "dev"
	commit    = "unknown"
	buildTime = "unknown"
)

func main() {
	if wantsVersion(os.Args) {
		fmt.Printf("forge-exporter %s (commit %s, built %s)\n", version, commit, buildTime)
		return
	}

	addr := env("FORGE_EXPORTER_ADDR", ":9108")
	socket := env("FORGE_AGENT_METRICS_SOCKET", "/tmp/forge-agent-metrics.sock")
	backups := env("FORGE_DATA_BACKUP_METRICS", "/var/lib/forge-data-backup/metrics")
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		body, err := scrapeUnixMetrics(r.Context(), socket)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		_, _ = w.Write(body)
		// Written by the backup job. It is missing until the job has run once.
		if extra, err := os.ReadFile(backups); err == nil { // #nosec G304 G703 -- a path from the settings of this service.
			_, _ = w.Write(extra)
		}
	})
	log.Printf("forge exporter listening on %s and scraping %s", addr, socket)
	server := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      10 * time.Second,
	}
	if err := server.ListenAndServe(); err != nil {
		log.Fatal(err)
	}
}

// scrapeUnixMetrics adapts the agent's local Unix-socket metrics endpoint into
// the TCP HTTP shape Prometheus expects. The C agent stays private to the host;
// this Go process is the only externally scraped listener.
func scrapeUnixMetrics(ctx context.Context, socket string) ([]byte, error) {
	dialer := net.Dialer{Timeout: 2 * time.Second}
	conn, err := dialer.DialContext(ctx, "unix", socket)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Write([]byte("GET /metrics HTTP/1.1\r\nHost: forge-agent\r\nConnection: close\r\n\r\n")); err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(conn)
	if err != nil {
		return nil, err
	}
	for i := 0; i+3 < len(raw); i++ {
		if raw[i] == '\r' && raw[i+1] == '\n' && raw[i+2] == '\r' && raw[i+3] == '\n' {
			return raw[i+4:], nil
		}
	}
	return raw, nil
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func wantsVersion(args []string) bool {
	if len(args) != 2 {
		return false
	}
	return args[1] == "--version" || args[1] == "-version" || args[1] == "version"
}
