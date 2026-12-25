package server

import (
	"context"
	"crypto/hmac"
	rand "crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"forge/control-plane/internal/config"
	"forge/control-plane/internal/forgeyaml"
	"forge/control-plane/internal/proxy"
	"forge/control-plane/internal/store"
	"forge/control-plane/internal/vault"
)

type Server struct {
	cfg   config.Config
	store *store.Store
	vault *vault.Vault
	proxy *proxy.Caddy
	hub   *eventHub

	// stopping ends long requests when the control plane shuts down.
	stopping <-chan struct{}
	// probes counts the failed health probes in a row of each running deployment.
	probesMu sync.Mutex
	probes   map[int64]int
	// routesStale is set while Caddy does not have the current routes.
	routesStale atomic.Bool
	// failures counts failed deployments for the alert. A gauge would also change when one is retried.
	failures atomic.Int64
}

//go:embed static/index.html
var landingPageHTML []byte

//go:embed static/site.webmanifest static/forgeLogos/*
var landingStaticFiles embed.FS

const manualDeployCloneTimeout = 20 * time.Second

func New(cfg config.Config, st *store.Store, vt *vault.Vault) *Server {
	return &Server{
		cfg:    cfg,
		store:  st,
		vault:  vt,
		proxy:  proxy.NewCaddy(cfg.CaddyAdminURL),
		hub:    newEventHub(),
		probes: make(map[int64]int),
	}
}

// Run serves the API and runs the control loop until ctx ends. It returns only after open requests and the loop have finished, so that the caller can close the store.
func (s *Server) Run(ctx context.Context) error {
	if err := os.MkdirAll(s.cfg.WorkDir, 0750); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.stopping = ctx.Done()
	httpServer := &http.Server{
		Addr:              s.cfg.Addr,
		Handler:           s.routes(ctx),
		ReadHeaderTimeout: 5 * time.Second,
	}
	loop := make(chan struct{})
	go func() {
		defer close(loop)
		var wait sync.WaitGroup
		if s.cfg.CommitStatus {
			wait.Go(func() { s.commitStatusLoop(ctx) })
		}
		s.schedulerLoop(ctx)
		wait.Wait()
	}()
	served := make(chan error, 1)
	go func() { served <- httpServer.ListenAndServe() }()
	log.Printf("forge control plane listening on %s", s.cfg.Addr)

	var err error
	select {
	case err = <-served:
		cancel()
	case <-ctx.Done():
		shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancelShutdown()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			log.Printf("some requests did not finish before the shutdown: %v", err)
		}
	}
	<-loop
	return err
}

func (s *Server) routes(ctx context.Context) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/metrics", s.handleMetrics)
	mux.HandleFunc("/api/v1/status", s.handlePublicStatus)
	mux.HandleFunc("/site.webmanifest", s.handleLandingStatic)
	mux.HandleFunc("/forgeLogos/", s.handleLandingStatic)
	mux.HandleFunc("/api/v1/tls/ask", s.handleTLSAsk)
	mux.HandleFunc("/api/v1/events", func(w http.ResponseWriter, r *http.Request) {
		if !s.authorizeAdmin(w, r) {
			return
		}
		s.hub.serve(ctx, w, r)
	})
	mux.HandleFunc("/api/v1/webhook/github", s.handleGitHubWebhook)
	mux.HandleFunc("/api/v1/repos", s.handleRepos)
	mux.HandleFunc("/api/v1/repos/", s.handleRepoSubroutes)
	mux.HandleFunc("/api/v1/agents", s.handleListAgents)
	mux.HandleFunc("/api/v1/agents/register", s.handleAgentRegister)
	mux.HandleFunc("/api/v1/agents/", s.handleAgentSubroutes)
	mux.HandleFunc("/api/v1/tasks/", s.handleTaskSubroutes)
	mux.HandleFunc("/api/v1/apps", s.handleListApps)
	mux.HandleFunc("/api/v1/apps/", s.handleAppSubroutes)
	mux.HandleFunc("/api/v1/deployments", s.handleDeployments)
	mux.HandleFunc("/api/v1/deployments/", s.handleDeploymentSubroutes)
	mux.HandleFunc("/", s.handleLandingPage)
	return mux
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleLandingPage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(landingPageHTML)
}

func (s *Server) handleLandingStatic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w)
		return
	}
	staticRoot, err := fs.Sub(landingStaticFiles, "static")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	http.FileServer(http.FS(staticRoot)).ServeHTTP(w, r)
}

func (s *Server) handlePublicStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	ctx := r.Context()
	agents, err := s.store.OnlineAgents(ctx, time.Now().Add(-s.cfg.OnlineWindow))
	if err != nil {
		log.Printf("public status agents query failed: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "status unavailable"})
		return
	}
	counts, err := s.store.DeploymentCounts(ctx)
	if err != nil {
		log.Printf("public status deployment counts failed: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "status unavailable"})
		return
	}
	running, err := s.store.ListDeploymentsByStatus(ctx, "running")
	if err != nil {
		log.Printf("public status running deployments failed: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "status unavailable"})
		return
	}
	apps := make(map[string]bool)
	for _, deployment := range running {
		apps[deployment.AppName] = true
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"workers_online": len(agents),
		"apps_running":   len(apps),
		"deployments": map[string]int64{
			"running": counts["running"],
			"failed":  counts["failed"],
			"pending": counts["pending"],
		},
		"generated_at": time.Now().UTC().Format(time.RFC3339),
	})
}

func (s *Server) handleDeployments(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if !s.authorizeAdmin(w, r) {
		return
	}
	if r.Method == http.MethodPost {
		s.handleManualDeploymentCreate(w, r)
		return
	}
	deployments, err := s.store.ListDeployments(r.Context(), 100)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	views := make([]deploymentView, 0, len(deployments))
	healthByID, err := s.deploymentHealthObservations(r.Context(), deployments)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	for _, deployment := range deployments {
		views = append(views, toDeploymentView(deployment))
		applyDeploymentHealth(&views[len(views)-1], healthByID[deployment.ID])
	}
	writeJSON(w, http.StatusOK, views)
}

func (s *Server) handleManualDeploymentCreate(w http.ResponseWriter, r *http.Request) {
	var req manualDeploymentCreateRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	repoFullName, ok, err := s.allowedRepoName(r.Context(), strings.TrimSpace(req.Repo))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if !ok {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "repository is not allowed"})
		return
	}
	branch := strings.TrimSpace(req.Branch)
	if branch == "" {
		branch = "main"
	}
	if !s.branchAllowed(branch) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "branch is not allowed"})
		return
	}
	commit := strings.TrimSpace(req.CommitSHA)
	if commit != "" && !validCommitSHA(commit) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid commit sha"})
		return
	}
	repoURL := "https://github.com/" + repoFullName + ".git"
	deployment, err := s.createDeploymentFromRepo(r.Context(), deploymentRequest{repoURL: repoURL, repoFullName: repoFullName, branch: branch, commit: commit, timeout: manualDeployCloneTimeout})
	if err != nil {
		writeDeploymentError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, toDeploymentView(deployment))
}

func (s *Server) handleDeploymentSubroutes(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeAdmin(w, r) {
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/deployments/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 1 {
		if r.Method != http.MethodDelete {
			methodNotAllowed(w)
			return
		}
		deploymentID, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid deployment id"})
			return
		}
		s.handleDeploymentCancel(w, r, deploymentID)
		return
	}
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	deploymentID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid deployment id"})
		return
	}
	switch parts[1] {
	case "logs":
		if r.Method != http.MethodGet {
			methodNotAllowed(w)
			return
		}
		page := 1
		limit := 200
		if raw := strings.TrimSpace(r.URL.Query().Get("page")); raw != "" {
			parsed, parseErr := strconv.Atoi(raw)
			if parseErr != nil || parsed <= 0 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid page"})
				return
			}
			page = parsed
		}
		if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
			parsed, parseErr := strconv.Atoi(raw)
			if parseErr != nil || parsed <= 0 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid limit"})
				return
			}
			limit = parsed
		}
		offset := (page - 1) * limit
		logs, err := s.store.ListTaskEventsByDeployment(r.Context(), deploymentID, limit, offset)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"deployment_id": deploymentID, "page": page, "limit": limit, "events": logs})
	case "retry":
		if r.Method != http.MethodPost {
			methodNotAllowed(w)
			return
		}
		s.handleDeploymentRetry(w, r, deploymentID)
	case "rollback":
		if r.Method != http.MethodPost {
			methodNotAllowed(w)
			return
		}
		s.handleDeploymentRollback(w, r, deploymentID)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleDeploymentRollback(w http.ResponseWriter, r *http.Request, deploymentID int64) {
	source, ok, err := s.store.GetDeployment(r.Context(), deploymentID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !validCommitSHA(source.CommitSHA) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "source deployment has no valid commit sha"})
		return
	}
	repoFullName := repoFullNameFromURL(source.RepoURL)
	if repoFullName == "" {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "source deployment repo url is not supported"})
		return
	}
	deployment, err := s.createDeploymentFromRepo(r.Context(), deploymentRequest{repoURL: source.RepoURL, repoFullName: repoFullName, branch: source.Branch, commit: source.CommitSHA, timeout: manualDeployCloneTimeout})
	if err != nil {
		writeDeploymentError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, toDeploymentView(deployment))
}

func (s *Server) handleDeploymentRetry(w http.ResponseWriter, r *http.Request, deploymentID int64) {
	changed, err := s.store.RetryDeployment(r.Context(), deploymentID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		http.NotFound(w, r)
	case errors.Is(err, store.ErrWrongState), errors.Is(err, store.ErrStopPending), errors.Is(err, store.ErrNotNewest):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
	default:
		s.announce(r.Context(), changed)
		writeJSON(w, http.StatusOK, map[string]interface{}{"status": "queued", "deployment_id": deploymentID})
	}
}

// handleDeploymentCancel stops a deployment in any state. It answers 202 while the agent still has to confirm.
func (s *Server) handleDeploymentCancel(w http.ResponseWriter, r *http.Request, deploymentID int64) {
	if r.Method != http.MethodDelete {
		methodNotAllowed(w)
		return
	}
	deployment, changed, err := s.store.StopDeployment(r.Context(), deploymentID)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.announce(r.Context(), changed)
	status := http.StatusOK
	if deployment.Status == "stopping" {
		status = http.StatusAccepted
	}
	writeJSON(w, status, map[string]interface{}{"status": deployment.Status, "deployment_id": deployment.ID})
}

func (s *Server) handleListAgents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	if !s.authorizeAdmin(w, r) {
		return
	}
	agents, err := s.store.OnlineAgents(r.Context(), time.Now().Add(-s.cfg.OnlineWindow))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if agents == nil {
		agents = []store.Agent{}
	}
	writeJSON(w, http.StatusOK, agents)
}

func (s *Server) handleListApps(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	if !s.authorizeAdmin(w, r) {
		return
	}
	deployments, err := s.store.LatestDeploymentPerApp(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	runningDeployments, err := s.store.LatestRunningDeploymentPerApp(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	runningByApp := make(map[string]store.Deployment, len(runningDeployments))
	for _, deployment := range runningDeployments {
		runningByApp[deployment.AppName] = deployment
	}
	healthByID, err := s.deploymentHealthObservations(r.Context(), deployments)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	domains, err := s.store.Domains(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	views := make([]deploymentView, 0, len(deployments))
	for _, deployment := range deployments {
		view := toDeploymentView(deployment)
		view.Domains = domains[deployment.AppName]
		if activeDeployment, ok := runningByApp[deployment.AppName]; ok {
			view.ActiveDeploymentID = activeDeployment.ID
			view.ActiveStatus = activeDeployment.Status
		}
		data, found, err := s.store.AppData(r.Context(), deployment.AppName)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if found {
			view.DataWorker, view.DataDirectory = data.AgentID, dataDirectory(deployment.AppName, data)
		}
		applyDeploymentHealth(&view, healthByID[deployment.ID])
		views = append(views, view)
	}
	writeJSON(w, http.StatusOK, views)
}

func (s *Server) handleRepos(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeAdmin(w, r) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		repos, err := s.repoViews(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"repos": repos})
	case http.MethodPost:
		var req repoAllowRequest
		if err := readJSON(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		repoFullName := strings.TrimSpace(req.Repo)
		if !validRepoName(repoFullName) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid repository"})
			return
		}
		if canonical, ok := s.staticAllowedRepoName(repoFullName); ok {
			view, err := s.repoView(r.Context(), canonical, "config")
			if err != nil {
				writeError(w, http.StatusInternalServerError, err)
				return
			}
			writeJSON(w, http.StatusOK, view)
			return
		}
		if err := s.store.UpsertAllowedRepo(r.Context(), repoFullName, "admin"); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		view, err := s.repoView(r.Context(), repoFullName, "admin")
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusCreated, view)
	default:
		methodNotAllowed(w)
	}
}

func (s *Server) handleRepoSubroutes(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeAdmin(w, r) {
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/repos/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) != 2 && (len(parts) != 3 || (parts[2] != "credential" && parts[2] != "webhook-secret")) {
		http.NotFound(w, r)
		return
	}
	if len(parts) == 2 && parts[1] == "credential" {
		s.handleOwnerCredential(w, r, parts[0])
		return
	}
	repoFullName := parts[0] + "/" + parts[1]
	if !validRepoName(repoFullName) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid repository"})
		return
	}
	canonicalRepo, ok, err := s.allowedRepoName(r.Context(), repoFullName)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if !ok {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "repository is not allowed"})
		return
	}
	repoFullName = canonicalRepo
	if len(parts) == 2 {
		if r.Method != http.MethodDelete {
			methodNotAllowed(w)
			return
		}
		if _, ok := s.staticAllowedRepoName(repoFullName); ok {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "repository is configured from environment"})
			return
		}
		if err := s.store.DeleteAllowedRepo(r.Context(), repoFullName); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
		return
	}
	if parts[2] == "webhook-secret" {
		if r.Method != http.MethodGet {
			methodNotAllowed(w)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]string{"repo": repoFullName, "secret": s.webhookSecret(repoFullName)})
		return
	}
	switch r.Method {
	case http.MethodGet:
		credentialKey, has, err := s.repoCredentialKey(r.Context(), repoFullName)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"repo": repoFullName, "has_credential": has, "credential_scope": credentialScope(repoFullName, credentialKey)})
	case http.MethodPut:
		s.handleRepoCredentialPut(w, r, repoFullName)
	case http.MethodDelete:
		if err := s.store.DeleteRepoCredential(r.Context(), repoFullName); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
	default:
		methodNotAllowed(w)
	}
}

func (s *Server) handleOwnerCredential(w http.ResponseWriter, r *http.Request, owner string) {
	if !safeRepoPart(owner) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid owner"})
		return
	}
	if ok, err := s.ownerAllowed(r.Context(), owner); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	} else if !ok {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "owner has no allowed repositories"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		has, err := s.store.HasRepoCredential(r.Context(), owner)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"owner": owner, "has_credential": has})
	case http.MethodPut:
		s.handleRepoCredentialPut(w, r, owner)
	case http.MethodDelete:
		if err := s.store.DeleteRepoCredential(r.Context(), owner); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
	default:
		methodNotAllowed(w)
	}
}

func (s *Server) handleRepoCredentialPut(w http.ResponseWriter, r *http.Request, repoFullName string) {
	var req repoCredentialPutRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	token := strings.TrimSpace(req.Token)
	if !isAcceptableRepoToken(token) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "token has invalid format"})
		return
	}
	nonce, ciphertext, err := s.vault.Encrypt(token, repoCredentialAAD(repoFullName))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := s.store.SetRepoCredential(r.Context(), store.RepoCredential{
		RepoFullName: repoFullName,
		Nonce:        nonce,
		Ciphertext:   ciphertext,
	}); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "stored"})
}

func (s *Server) handleTLSAsk(w http.ResponseWriter, r *http.Request) {
	// Caddy calls this during On-Demand TLS. Only the base domain and the hosts and domains of running apps may receive certificates.
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	domain := normalizeDomain(r.URL.Query().Get("domain"))
	allowed, err := s.tlsDomainAllowed(r.Context(), domain)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if !allowed {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) tlsDomainAllowed(ctx context.Context, domain string) (bool, error) {
	if !validDNSName(domain) {
		return false, nil
	}
	base := normalizeDomain(s.cfg.BaseDomain)
	if domain == base {
		return true, nil
	}
	if !strings.HasSuffix(domain, "."+base) {
		return s.store.HasRunningAppWithDomain(ctx, domain)
	}
	return s.store.HasRunningDeploymentHost(ctx, domain)
}

func (s *Server) handleGitHubWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	// Webhook bodies are bounded before signature verification so a public
	// endpoint cannot force unbounded memory growth.
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	// The repository named in the body only selects the secret. Nothing else is used before the signature matches.
	var payload githubPushPayload
	parseErr := json.Unmarshal(body, &payload)
	if !verifyGitHubSignature(body, s.webhookSecret(payload.Repository.FullName), r.Header.Get("X-Hub-Signature-256")) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid github signature"})
		return
	}
	event := r.Header.Get("X-GitHub-Event")
	if event != "push" {
		if event == "ping" {
			writeJSON(w, http.StatusAccepted, map[string]string{"status": "pong"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported github event"})
		return
	}

	if parseErr != nil {
		writeError(w, http.StatusBadRequest, parseErr)
		return
	}
	if !validCommitSHA(payload.After) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid commit sha"})
		return
	}
	branch, ok := branchFromRef(payload.Ref)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "only branch push events are supported"})
		return
	}
	if !s.branchAllowed(branch) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "branch is not allowed"})
		return
	}
	if !validRepoName(payload.Repository.FullName) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid repository full_name"})
		return
	}
	repoFullName, ok, err := s.allowedRepoName(r.Context(), payload.Repository.FullName)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if !ok {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "repository is not allowed"})
		return
	}
	repoURL, err := s.repoCloneURL(r.Context(), payload)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	digest := sha256.Sum256(body)
	deployment, err := s.createDeploymentFromRepo(r.Context(), deploymentRequest{
		repoURL:      repoURL,
		repoFullName: repoFullName,
		branch:       branch,
		commit:       payload.After,
		tipOnly:      true,
		delivery:     hex.EncodeToString(digest[:]),
		timeout:      2 * time.Minute,
	})
	if errors.Is(err, errNotBranchTip) || errors.Is(err, store.ErrAlreadyDelivered) {
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "ignored", "reason": err.Error()})
		return
	}
	if err != nil {
		writeDeploymentError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, deployment)
}

func (s *Server) handleAgentRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	agent, ok := s.authorizeAgent(w, r)
	if !ok {
		return
	}
	var req agentRegisterRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if req.ID != agent.ID {
		writeAgentMismatch(w)
		return
	}
	reported := limitToEnrolment(store.Agent{
		ID:             agent.ID,
		Hostname:       req.Hostname,
		CPUCapacity:    req.CPUCapacity,
		MemoryCapacity: req.MemoryCapacity,
		CPUUsed:        req.CPUUsed,
		MemoryUsed:     req.MemoryUsed,
	}, agent)
	err := s.store.UpsertAgent(r.Context(), reported)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "registered"})
}

func (s *Server) handleAgentSubroutes(w http.ResponseWriter, r *http.Request) {
	agent, ok := s.authorizeAgent(w, r)
	if !ok {
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/agents/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if parts[0] != agent.ID {
		writeAgentMismatch(w)
		return
	}
	if len(parts) == 4 && parts[1] == "tasks" && parts[3] == "repo-credential" {
		taskID, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid task id"})
			return
		}
		s.handleAgentRepoCredential(w, r, parts[0], taskID)
		return
	}
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	agentID, action := parts[0], parts[1]
	switch action {
	case "heartbeat":
		s.handleAgentHeartbeat(w, r, agentID)
	case "tasks":
		s.handleAgentTasks(w, r, agentID)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleAgentRepoCredential(w http.ResponseWriter, r *http.Request, agentID string, taskID int64) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	// Credentials are task-scoped and should never be cached by an intermediary.
	w.Header().Set("Cache-Control", "no-store")
	task, ok, err := s.store.GetTask(r.Context(), taskID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if !ok {
		http.NotFound(w, r)
		return
	}
	if task.AgentID != agentID || task.Status != "in_progress" || (task.Type != "build" && task.Type != "run") || task.Action() == "stop" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "credential is not available for this task"})
		return
	}
	deployment, ok, err := s.store.GetDeployment(r.Context(), task.DeploymentID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if !ok {
		http.NotFound(w, r)
		return
	}
	repoFullName := repoFullNameFromURL(deployment.RepoURL)
	if repoFullName == "" {
		writeJSON(w, http.StatusNotFound, map[string]interface{}{"has_credential": false})
		return
	}
	token, err := s.resolveRepoToken(r.Context(), repoFullName)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if token == "" {
		writeJSON(w, http.StatusNotFound, map[string]interface{}{"has_credential": false})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"username": "x-token-auth",
		"password": token,
	})
}

func (s *Server) handleAgentHeartbeat(w http.ResponseWriter, r *http.Request, agentID string) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	var req agentHeartbeatRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	known, err := s.store.UpdateAgentHeartbeat(r.Context(), agentID, max(req.CPUUsed, 0), max(req.MemoryUsed, 0))
	if err == nil && known && req.TaskID > 0 {
		err = s.store.RenewLease(r.Context(), agentID, req.TaskID)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if !known {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "agent is not registered"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleAgentTasks(w http.ResponseWriter, r *http.Request, agentID string) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	// An agent asks for work only when it has none, so whatever it had started before is lost.
	changed, err := s.store.RecoverAgentTasks(r.Context(), agentID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.announce(r.Context(), changed)
	deadline := time.Now().Add(s.cfg.TaskPollTimeout)
	for {
		task, err := s.store.ClaimNextTask(r.Context(), agentID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if task != nil {
			payload, err := s.claimedPayload(r.Context(), task)
			if err != nil {
				log.Printf("task %d cannot be delivered: %q", task.ID, err.Error()) // #nosec G706 -- %q escapes line breaks.
				// Fail it now instead of letting its lease expire.
				changed, err := s.store.FinishTask(r.Context(), task.ID, store.Outcome{Message: err.Error(), RequestID: fmt.Sprintf("task-%d", task.ID)})
				if err != nil && !errors.Is(err, store.ErrTaskAlreadyCompleted) {
					writeError(w, http.StatusInternalServerError, err)
					return
				}
				s.announce(r.Context(), changed)
				continue
			}
			requestID := taskRequestID(task.PayloadJSON)
			if requestID == "" {
				requestID = fmt.Sprintf("task-%d", task.ID)
			}
			payload["id"] = task.ID
			payload["type"] = task.Type
			payload["deployment_id"] = task.DeploymentID
			payload["request_id"] = requestID
			_, _ = s.store.AddTaskEvent(r.Context(), store.TaskEvent{
				TaskID:       task.ID,
				DeploymentID: task.DeploymentID,
				RequestID:    requestID,
				Level:        "info",
				Message:      "task claimed by agent " + agentID,
			})
			writeJSON(w, http.StatusOK, payload)
			return
		}
		if time.Now().After(deadline) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-s.stopping:
			w.WriteHeader(http.StatusNoContent)
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (s *Server) handleTaskSubroutes(w http.ResponseWriter, r *http.Request) {
	agent, ok := s.authorizeAgent(w, r)
	if !ok {
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/tasks/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	taskID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid task id"})
		return
	}
	task, ok, err := s.store.GetTask(r.Context(), taskID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if !ok || task.AgentID != agent.ID {
		// The same answer for both, so that an agent cannot probe for the tasks of others.
		http.NotFound(w, r)
		return
	}
	switch parts[1] {
	case "events":
		s.handleTaskEvent(w, r, task)
	case "complete":
		s.handleTaskComplete(w, r, agent, task)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleTaskEvent(w http.ResponseWriter, r *http.Request, task store.Task) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	var req taskEventRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if req.Level == "" {
		req.Level = "info"
	}
	requestID := req.RequestID
	if requestID == "" {
		requestID = taskRequestID(task.PayloadJSON)
	}
	if requestID == "" {
		requestID = fmt.Sprintf("task-%d", task.ID)
	}
	if err := s.store.TouchTask(r.Context(), task.ID); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	event, err := s.store.AddTaskEvent(r.Context(), store.TaskEvent{
		TaskID:       task.ID,
		DeploymentID: task.DeploymentID,
		RequestID:    requestID,
		Level:        req.Level,
		Message:      req.Message,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.hub.publish("log", event)
	writeJSON(w, http.StatusAccepted, event)
}

func (s *Server) handleTaskComplete(w http.ResponseWriter, r *http.Request, agent config.Agent, task store.Task) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	var req taskCompleteRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if req.Status != "succeeded" && req.Status != "failed" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "status must be succeeded or failed"})
		return
	}
	requestID := req.RequestID
	if requestID == "" {
		requestID = taskRequestID(task.PayloadJSON)
	}
	if requestID == "" {
		requestID = fmt.Sprintf("task-%d", task.ID)
	}
	if err := s.finishTask(r.Context(), agent, task, store.Outcome{Succeeded: req.Status == "succeeded", Message: req.Message, RequestID: requestID}); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "recorded"})
}

func (s *Server) handleAppSubroutes(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeAdmin(w, r) {
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/apps/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	appName := parts[0]
	if len(parts) == 1 && appName != "" {
		s.handleAppRelease(w, r, appName)
		return
	}
	if len(parts) == 2 && parts[1] == "data" {
		s.handleAppData(w, r, appName)
		return
	}
	if (len(parts) == 2 || len(parts) == 3) && parts[1] == "domains" {
		s.handleAppDomains(w, r, appName, strings.Join(parts[2:], ""))
		return
	}
	if len(parts) < 2 || parts[1] != "secrets" {
		http.NotFound(w, r)
		return
	}
	if len(parts) == 2 && r.Method == http.MethodGet {
		keys, err := s.store.ListSecretKeys(r.Context(), appName)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"app": appName, "keys": keys})
		return
	}
	if len(parts) != 3 || (r.Method != http.MethodPut && r.Method != http.MethodDelete) {
		methodNotAllowed(w)
		return
	}
	key := parts[2]
	if r.Method == http.MethodDelete {
		if err := s.store.DeleteSecret(r.Context(), appName, key); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
		return
	}
	var req secretPutRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if req.Repo != "" && !s.claimAppForSecret(w, r, appName, req.Repo) {
		return
	}
	if !forgeyaml.ValidEnvName(key) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid secret name"})
		return
	}
	if strings.ContainsRune(req.Value, 0) || len(key)+len(req.Value) > maxSecretBytes {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("a secret must not contain zero bytes or exceed %d KiB", maxSecretBytes>>10)})
		return
	}
	nonce, ciphertext, err := s.vault.Encrypt(req.Value, appName+":"+key)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if err := s.store.SetSecret(r.Context(), store.Secret{
		AppName:    appName,
		Key:        key,
		Nonce:      nonce,
		Ciphertext: ciphertext,
	}); errors.Is(err, store.ErrAppUnclaimed) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error() + "; send \"repo\": \"owner/name\" with the secret"})
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "stored"})
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	if !s.authorizeLocalhostOrAdmin(w, r) {
		return
	}
	ctx := r.Context()
	deploymentCounts, err := s.store.DeploymentCounts(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	taskCounts, err := s.store.TaskCounts(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	agents, err := s.store.OnlineAgents(ctx, time.Now().Add(-s.cfg.OnlineWindow))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	appHealth, err := s.store.AppHealth(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	routesInSync := int64(1)
	if s.routesStale.Load() {
		routesInSync = 0
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	writeMetric(w, "forge_deployments", "gauge", "Deployments by state.", "status", deploymentCounts)
	writeMetric(w, "forge_deployment_failures_total", "counter", "Deployments that failed since the control plane started.", "", map[string]int64{"": s.failures.Load()})
	writeMetric(w, "forge_apps", "gauge", "Apps by health.", "state", appHealth)
	writeMetric(w, "forge_tasks", "gauge", "Tasks by state.", "status", taskCounts)
	writeMetric(w, "forge_routes_in_sync", "gauge", "Whether Caddy has the current app routes.", "", map[string]int64{"": routesInSync})
	writeMetric(w, "forge_agents_online", "gauge", "Online worker agents.", "", map[string]int64{"": int64(len(agents))})
	if s.cfg.BackupDir != "" {
		writeMetric(w, "forge_last_backup_timestamp_seconds", "gauge", "Time of the newest database backup, or 0.", "", map[string]int64{"": lastBackup(s.cfg.BackupDir)})
	}
}

// writeMetric writes one metric with a value per label, or a single value if label is empty.
func writeMetric(w io.Writer, name string, kind string, help string, label string, values map[string]int64) {
	_, _ = fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind)
	for _, key := range slices.Sorted(maps.Keys(values)) {
		if label == "" {
			_, _ = fmt.Fprintf(w, "%s %d\n", name, values[key])
		} else {
			_, _ = fmt.Fprintf(w, "%s{%s=%q} %d\n", name, label, key, values[key])
		}
	}
}

// lastBackup returns when the newest backup was finished. The backup job gives a file its final name only after checking it.
func lastBackup(dir string) int64 {
	files, _ := filepath.Glob(filepath.Join(dir, "forge-*.db.gz"))
	var newest int64
	for _, file := range files {
		if info, err := os.Stat(file); err == nil {
			newest = max(newest, info.ModTime().Unix())
		}
	}
	return newest
}

func agentsWithTaskCapacity(agents []store.Agent, activeTasks map[string]int, maxTasks int) []store.Agent {
	if maxTasks <= 0 {
		maxTasks = 1
	}
	available := make([]store.Agent, 0, len(agents))
	for _, agent := range agents {
		if activeTasks[agent.ID] < maxTasks {
			available = append(available, agent)
		}
	}
	return available
}

func chooseDeploymentPortForAgent(deploymentID int64, used map[int]bool, start int, end int, agentAddress string) (int, error) {
	// Start with Forge's deterministic port choice, then probe the worker to
	// avoid reusing a port still held by an orphaned process.
	for {
		port, err := chooseDeploymentPort(deploymentID, used, start, end)
		if err != nil {
			return 0, err
		}
		if !portAppearsBound(agentAddress, port) {
			return port, nil
		}
		used[port] = true
	}
}

func portAppearsBound(agentAddress string, port int) bool {
	// The database tracks assigned ports, but the kernel is the final authority.
	if strings.TrimSpace(agentAddress) == "" || port <= 0 {
		return false
	}
	dialer := net.Dialer{Timeout: portProbeTimeout}
	conn, err := dialer.DialContext(context.Background(), "tcp", net.JoinHostPort(agentAddress, strconv.Itoa(port)))
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func (s *Server) taskPayload(ctx context.Context, deployment store.Deployment, appConfig forgeyaml.Config) (map[string]interface{}, error) {
	repoFullName := repoFullNameFromURL(deployment.RepoURL)
	hasRepoCredential := false
	if repoFullName != "" {
		_, has, err := s.repoCredentialKey(ctx, repoFullName)
		if err != nil {
			return nil, err
		}
		hasRepoCredential = has
	}
	// The payload tells the agent whether a repo credential exists, not the
	// credential itself. The agent must request it after claiming the task.
	return map[string]interface{}{
		"deployment_id":            deployment.ID,
		"app_name":                 deployment.AppName,
		"repo_url":                 deployment.RepoURL,
		"repo_full_name":           repoFullName,
		"repo_credential_required": hasRepoCredential,
		"request_id":               newRequestID(),
		"commit_sha":               deployment.CommitSHA,
		"branch":                   deployment.Branch,
		"runtime":                  appConfig.Runtime,
		"host":                     deployment.Host,
		"workdir":                  filepath.Join(s.cfg.DefaultAgentRoot, sanitizeHost(deployment.AppName), strconv.FormatInt(deployment.ID, 10)),
		"build_commands":           appConfig.Build.Commands,
		"run_command":              appConfig.Run.Command,
		"port":                     deploymentPort(deployment, appConfig),
		"resources": map[string]interface{}{
			"memory":       appConfig.Resources.Memory,
			"memory_bytes": appConfig.Resources.MemoryBytes,
			"cpu":          appConfig.Resources.CPU,
		},
		"health": map[string]interface{}{
			"path":        appConfig.Health.Path,
			"interval_ms": durationMillis(appConfig.Health.Interval),
			"timeout_ms":  durationMillis(appConfig.Health.Timeout),
			"retries":     appConfig.Health.Retries,
		},
		// Only the names are stored. The values are decrypted when the agent claims the task.
		"env_keys": appConfig.Env,
		// Replaced by the volume when the agent claims the task.
		"data": appConfig.Data,
	}, nil
}

// durationMillis converts a duration that the manifest parser already accepted.
func durationMillis(value string) int64 {
	duration, _ := time.ParseDuration(value)
	return max(duration.Milliseconds(), 1)
}

func taskRequestID(payloadJSON string) string {
	if payloadJSON == "" {
		return ""
	}
	var payload map[string]interface{}
	if err := json.Unmarshal([]byte(payloadJSON), &payload); err != nil {
		return ""
	}
	requestID, _ := payload["request_id"].(string)
	return requestID
}

func newRequestID() string {
	var bytes [8]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		return fmt.Sprintf("req-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(bytes[:])
}

func deploymentPort(deployment store.Deployment, appConfig forgeyaml.Config) int {
	if deployment.TargetPort > 0 {
		return deployment.TargetPort
	}
	return appConfig.Run.Port
}

func toDeploymentView(deployment store.Deployment) deploymentView {
	return deploymentView{
		ID:              deployment.ID,
		AppName:         deployment.AppName,
		RepoURL:         deployment.RepoURL,
		CommitSHA:       deployment.CommitSHA,
		Branch:          deployment.Branch,
		Status:          deployment.Status,
		AssignedAgentID: deployment.AssignedAgentID,
		Host:            deployment.Host,
		TargetPort:      deployment.TargetPort,
		CreatedAt:       deployment.CreatedAt,
		UpdatedAt:       deployment.UpdatedAt,
	}
}

func (s *Server) deploymentHealthObservations(ctx context.Context, deployments []store.Deployment) (map[int64]store.DeploymentHealthObservation, error) {
	ids := make([]int64, 0, len(deployments))
	for _, deployment := range deployments {
		ids = append(ids, deployment.ID)
	}
	return s.store.DeploymentHealthObservationsByDeploymentIDs(ctx, ids)
}

func applyDeploymentHealth(view *deploymentView, observation store.DeploymentHealthObservation) {
	if observation.DeploymentID == 0 {
		return
	}
	view.HealthStatus = observation.Status
	view.HealthReason = observation.Reason
	view.HealthCheckedAt = &observation.CheckedAt
	view.HealthUpdatedAt = &observation.UpdatedAt
}

func chooseDeploymentPort(deploymentID int64, used map[int]bool, start int, end int) (int, error) {
	if start <= 0 || end <= 0 || start > end {
		start = 20000
		end = 39999
	}
	span := end - start + 1
	offset := 0
	if deploymentID > 0 {
		offset = int((deploymentID - 1) % int64(span))
	}
	for i := 0; i < span; i++ {
		port := start + ((offset + i) % span)
		if !used[port] {
			return port, nil
		}
	}
	return 0, fmt.Errorf("no free app ports in range %d-%d", start, end)
}

var (
	errNotBranchTip = errors.New("the commit is no longer the newest one on its branch")
	errReservedName = errors.New("this app name is reserved for the Forge admin console")
)

// deploymentRequest says what to deploy. Webhooks set tipOnly and delivery, because their content comes from outside; an operator may choose any commit.
type deploymentRequest struct {
	repoURL      string
	repoFullName string
	branch       string
	commit       string
	tipOnly      bool
	delivery     string
	timeout      time.Duration
}

// createDeploymentFromRepo reads and validates the manifest first, so that a bad one fails before any task, port or process exists.
func (s *Server) createDeploymentFromRepo(ctx context.Context, request deploymentRequest) (store.Deployment, error) {
	appConfig, resolvedCommit, err := s.cloneAndParseForgeYAML(ctx, request)
	if err != nil {
		return store.Deployment{}, err
	}
	if err := s.validateReservedName(appConfig.Name, request.repoFullName); err != nil {
		return store.Deployment{}, err
	}
	configJSON, err := json.Marshal(appConfig)
	if err != nil {
		return store.Deployment{}, err
	}
	deployment, err := s.store.CreateDeploymentForRepo(ctx, request.repoFullName, request.delivery, store.Deployment{
		AppName:    appConfig.Name,
		RepoURL:    request.repoURL,
		CommitSHA:  resolvedCommit,
		Branch:     request.branch,
		Status:     "pending",
		ConfigJSON: string(configJSON),
		Host:       appConfig.Name + "." + strings.TrimPrefix(s.cfg.BaseDomain, "."),
	})
	if err != nil {
		return store.Deployment{}, err
	}
	s.hub.publish("deployment", deployment)
	return deployment, nil
}

func (s *Server) cloneAndParseForgeYAML(ctx context.Context, request deploymentRequest) (forgeyaml.Config, string, error) {
	repoURL, repoFullName, branch, commit, timeout := request.repoURL, request.repoFullName, request.branch, request.commit, request.timeout
	target := filepath.Join(s.cfg.WorkDir, "repos", strconv.FormatInt(time.Now().UnixNano(), 10))
	defer func() { _ = os.RemoveAll(target) }()
	if err := os.MkdirAll(filepath.Dir(target), 0750); err != nil {
		return forgeyaml.Config{}, "", err
	}
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	cloneCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	gitEnv := os.Environ()
	token, err := s.resolveRepoToken(ctx, repoFullName)
	if err != nil {
		return forgeyaml.Config{}, "", err
	}
	if token != "" {
		askpassPath, cleanup, err := writeAskpassHelper()
		if err != nil {
			return forgeyaml.Config{}, "", fmt.Errorf("askpass setup: %w", err)
		}
		defer cleanup()
		gitEnv = append(gitEnv,
			"GIT_ASKPASS="+askpassPath,
			"GIT_TERMINAL_PROMPT=0",
			"GIT_USERNAME=x-token-auth",
			"GIT_PASSWORD="+token,
		)
	}

	// #nosec G204 -- branch and repoURL are validated before git sees them, and -- prevents repoURL from being parsed as a flag.
	cmd := exec.CommandContext(cloneCtx, "git", "clone", "--depth=1", "--branch", branch, "--no-checkout", "--", repoURL, target)
	cmd.Env = gitEnv
	if output, err := cmd.CombinedOutput(); err != nil {
		_ = output
		if token == "" {
			return forgeyaml.Config{}, "", fmt.Errorf("git clone failed for %s; if this repository is private, register a credential first", repoFullName)
		}
		return forgeyaml.Config{}, "", fmt.Errorf("git clone failed for %s; verify the registered credential", repoFullName)
	}
	if commit != "" && !request.tipOnly {
		if !validCommitSHA(commit) {
			return forgeyaml.Config{}, "", fmt.Errorf("invalid commit sha")
		}
		fetch := exec.CommandContext(cloneCtx, "git", "-C", target, "fetch", "--depth=1", "origin", commit) // #nosec G204 -- commit is restricted to a hex object id.
		fetch.Env = gitEnv
		if output, err := fetch.CombinedOutput(); err != nil {
			_ = output
			return forgeyaml.Config{}, "", fmt.Errorf("git fetch failed for %s", repoFullName)
		}
		checkout := exec.CommandContext(cloneCtx, "git", "-C", target, "checkout", "--detach", commit) // #nosec G204 -- commit is restricted to a hex object id.
		checkout.Env = gitEnv
		if output, err := checkout.CombinedOutput(); err != nil {
			_ = output
			return forgeyaml.Config{}, "", fmt.Errorf("git checkout failed for %s", repoFullName)
		}
	} else {
		// #nosec G204 -- target is a freshly created clone directory under the configured work dir; remaining args are constants.
		checkout := exec.CommandContext(cloneCtx, "git", "-C", target, "checkout", "--detach", "HEAD")
		checkout.Env = gitEnv
		if output, err := checkout.CombinedOutput(); err != nil {
			_ = output
			return forgeyaml.Config{}, "", fmt.Errorf("git checkout failed for %s", repoFullName)
		}
	}
	// #nosec G204 -- target is a freshly created clone directory under the configured work dir; remaining args are constants.
	revParse := exec.CommandContext(cloneCtx, "git", "-C", target, "rev-parse", "HEAD")
	revParse.Env = gitEnv
	output, err := revParse.Output()
	if err != nil {
		return forgeyaml.Config{}, "", fmt.Errorf("git rev-parse failed for %s", repoFullName)
	}
	resolvedCommit := strings.TrimSpace(string(output))
	if !validCommitSHA(resolvedCommit) {
		return forgeyaml.Config{}, "", fmt.Errorf("resolved commit sha is invalid")
	}
	if request.tipOnly && !strings.EqualFold(resolvedCommit, commit) {
		return forgeyaml.Config{}, "", errNotBranchTip
	}
	data, err := readManifest(filepath.Join(target, "forge.yaml"))
	if err != nil {
		return forgeyaml.Config{}, "", fmt.Errorf("read forge.yaml: %w", err)
	}
	appConfig, err := forgeyaml.Parse(data)
	if err != nil {
		return forgeyaml.Config{}, "", err
	}
	return appConfig, resolvedCommit, nil
}

func (s *Server) resolveRepoToken(ctx context.Context, repoFullName string) (string, error) {
	if repoFullName == "" {
		return "", nil
	}
	credentialKey, ok, err := s.repoCredentialKey(ctx, repoFullName)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", nil
	}
	cred, ok, err := s.store.GetRepoCredential(ctx, credentialKey)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", nil
	}
	token, err := s.vault.Decrypt(cred.Nonce, cred.Ciphertext, repoCredentialAAD(credentialKey))
	if err != nil {
		return "", fmt.Errorf("decrypt repo credential: %w", err)
	}
	return token, nil
}

func (s *Server) repoCredentialKey(ctx context.Context, repoFullName string) (string, bool, error) {
	if repoFullName == "" {
		return "", false, nil
	}
	if has, err := s.store.HasRepoCredential(ctx, repoFullName); err != nil {
		return "", false, err
	} else if has {
		return repoFullName, true, nil
	}
	owner, _, ok := strings.Cut(repoFullName, "/")
	if !ok || owner == "" {
		return "", false, nil
	}
	if has, err := s.store.HasRepoCredential(ctx, owner); err != nil {
		return "", false, err
	} else if has {
		return owner, true, nil
	}
	return "", false, nil
}

func writeAskpassHelper() (string, func(), error) {
	f, err := os.CreateTemp("", "forge-askpass-*") // #nosec G302 -- CreateTemp returns a 0600 file, and we chmod it to 0700 before use.
	if err != nil {
		return "", nil, err
	}
	path := f.Name()
	_, writeErr := f.WriteString(`#!/bin/sh
case "$1" in
  *Username*) printf '%s' "${GIT_USERNAME:-x-token-auth}" ;;
  *) printf '%s' "$GIT_PASSWORD" ;;
esac
`)
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(path)
		if writeErr != nil {
			return "", nil, writeErr
		}
		return "", nil, closeErr
	}
	if err := os.Chmod(path, 0700); err != nil { // #nosec G302 -- the helper is executable and contains no secret material.
		_ = os.Remove(path)
		return "", nil, err
	}
	return path, func() { _ = os.Remove(path) }, nil
}

func chooseAgent(agents []store.Agent, requiredCPU float64, requiredMemory int64) (store.Agent, bool) {
	var chosen store.Agent
	bestScore := -1.0
	for _, agent := range agents {
		freeCPU := agent.CPUCapacity - agent.CPUUsed
		freeMemory := agent.MemoryCapacity - agent.MemoryUsed
		if agent.CPUCapacity > 0 && freeCPU < requiredCPU {
			continue
		}
		if agent.MemoryCapacity > 0 && freeMemory < requiredMemory {
			continue
		}
		score := freeCPU + float64(freeMemory)/(1024*1024*1024)
		if score > bestScore {
			bestScore = score
			chosen = agent
		}
	}
	return chosen, bestScore >= 0
}

func verifyGitHubSignature(body []byte, secret string, signature string) bool {
	if secret == "" {
		return false
	}
	const prefix = "sha256="
	if !strings.HasPrefix(signature, prefix) {
		return false
	}
	expectedMAC := hmac.New(sha256.New, []byte(secret))
	expectedMAC.Write(body)
	expected := make([]byte, len(prefix)+hex.EncodedLen(expectedMAC.Size()))
	copy(expected, prefix)
	hex.Encode(expected[len(prefix):], expectedMAC.Sum(nil))
	return hmac.Equal([]byte(signature), expected)
}

func branchFromRef(ref string) (string, bool) {
	const prefix = "refs/heads/"
	if !strings.HasPrefix(ref, prefix) {
		return "", false
	}
	branch := strings.TrimPrefix(ref, prefix)
	return branch, isSafeBranchName(branch)
}

func validCommitSHA(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	for _, r := range value {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') {
			continue
		}
		return false
	}
	return true
}

func validRepoName(value string) bool {
	if len(value) > 200 {
		return false
	}
	owner, repo, ok := strings.Cut(value, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return false
	}
	return safeRepoPart(owner) && safeRepoPart(repo)
}

func safeRepoPart(value string) bool {
	if value == "." || value == ".." || strings.HasPrefix(value, ".") || strings.HasPrefix(value, "-") {
		return false
	}
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.' {
			continue
		}
		return false
	}
	return true
}

func isSafeBranchName(value string) bool {
	if value == "" || strings.HasPrefix(value, "-") || strings.HasPrefix(value, "/") || strings.HasSuffix(value, "/") {
		return false
	}
	if strings.Contains(value, "..") || strings.Contains(value, "@{") || strings.Contains(value, "\\") {
		return false
	}
	if strings.HasSuffix(value, ".lock") {
		return false
	}
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			continue
		}
		switch r {
		case '/', '.', '_', '-':
			continue
		default:
			return false
		}
	}
	return true
}

func repoFullNameFromURL(repoURL string) string {
	u, err := url.Parse(repoURL)
	if err != nil || u.Scheme != "https" || u.Host != "github.com" || u.User != nil {
		return ""
	}
	path := strings.TrimPrefix(strings.TrimSuffix(u.Path, ".git"), "/")
	if !validRepoName(path) {
		return ""
	}
	return path
}

func repoCredentialAAD(repoFullName string) string {
	return "repo_credential:" + repoFullName
}

func isAcceptableRepoToken(token string) bool {
	if len(token) < 20 || len(token) > 512 {
		return false
	}
	for _, r := range token {
		if r <= 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// validateReservedName keeps the console's configured name, and "admin" in any case, for the console's repository.
func (s *Server) validateReservedName(appName string, repoFullName string) error {
	if appName != "admin" && appName != s.cfg.AdminAppName {
		return nil
	}
	if appName != s.cfg.AdminAppName || s.cfg.AdminAppRepo == "" || !strings.EqualFold(repoFullName, s.cfg.AdminAppRepo) {
		return errReservedName
	}
	return nil
}

func (s *Server) staticAllowedRepoName(fullName string) (string, bool) {
	for _, allowed := range s.cfg.AllowedRepos {
		if strings.EqualFold(allowed, fullName) {
			return allowed, true
		}
	}
	return "", false
}

func (s *Server) allowedRepoName(ctx context.Context, fullName string) (string, bool, error) {
	if allowed, ok := s.staticAllowedRepoName(fullName); ok {
		return allowed, true, nil
	}
	repos, err := s.store.ListAllowedRepos(ctx)
	if err != nil {
		return "", false, err
	}
	for _, repo := range repos {
		if strings.EqualFold(repo.RepoFullName, fullName) {
			return repo.RepoFullName, true, nil
		}
	}
	return "", false, nil
}

func (s *Server) allowedRepoEntries(ctx context.Context) ([]repoView, error) {
	seen := make(map[string]repoView)
	for _, repo := range s.cfg.AllowedRepos {
		repo = strings.TrimSpace(repo)
		if repo == "" {
			continue
		}
		seen[strings.ToLower(repo)] = repoView{Repo: repo, Source: "config"}
	}
	repos, err := s.store.ListAllowedRepos(ctx)
	if err != nil {
		return nil, err
	}
	for _, repo := range repos {
		if repo.RepoFullName == "" {
			continue
		}
		key := strings.ToLower(repo.RepoFullName)
		if _, ok := seen[key]; ok {
			continue
		}
		source := repo.Source
		if source == "" {
			source = "admin"
		}
		seen[key] = repoView{Repo: repo.RepoFullName, Source: source}
	}
	result := make([]repoView, 0, len(seen))
	for _, repo := range seen {
		result = append(result, repo)
	}
	sort.Slice(result, func(i, j int) bool {
		return strings.ToLower(result[i].Repo) < strings.ToLower(result[j].Repo)
	})
	return result, nil
}

func (s *Server) repoViews(ctx context.Context) ([]repoView, error) {
	repos, err := s.allowedRepoEntries(ctx)
	if err != nil {
		return nil, err
	}
	for i := range repos {
		credentialKey, hasCredential, err := s.repoCredentialKey(ctx, repos[i].Repo)
		if err != nil {
			return nil, err
		}
		repos[i].HasCredential = hasCredential
		repos[i].CredentialScope = credentialScope(repos[i].Repo, credentialKey)
	}
	return repos, nil
}

func (s *Server) repoView(ctx context.Context, repoFullName string, source string) (repoView, error) {
	credentialKey, hasCredential, err := s.repoCredentialKey(ctx, repoFullName)
	if err != nil {
		return repoView{}, err
	}
	return repoView{Repo: repoFullName, Source: source, HasCredential: hasCredential, CredentialScope: credentialScope(repoFullName, credentialKey)}, nil
}

func credentialScope(repoFullName string, credentialKey string) string {
	if credentialKey == "" {
		return ""
	}
	if strings.EqualFold(repoFullName, credentialKey) {
		return "repo"
	}
	return "owner:" + credentialKey
}

func (s *Server) ownerAllowed(ctx context.Context, owner string) (bool, error) {
	repos, err := s.allowedRepoEntries(ctx)
	if err != nil {
		return false, err
	}
	for _, repo := range repos {
		repoOwner, _, ok := strings.Cut(repo.Repo, "/")
		if ok && strings.EqualFold(repoOwner, owner) {
			return true, nil
		}
	}
	return false, nil
}

func (s *Server) branchAllowed(branch string) bool {
	for _, allowed := range s.cfg.AllowedBranches {
		if allowed == branch {
			return true
		}
	}
	return false
}

func (s *Server) repoCloneURL(ctx context.Context, payload githubPushPayload) (string, error) {
	if s.cfg.AllowLocalRepos && strings.HasPrefix(strings.ToLower(payload.Repository.FullName), "local/") {
		repoURL := strings.TrimSpace(payload.Repository.CloneURL)
		if repoURL == "" {
			repoURL = strings.TrimSpace(payload.Repository.URL)
		}
		if repoURL == "" {
			return "", fmt.Errorf("local repository reference rejected")
		}
		repoURL = strings.TrimPrefix(repoURL, "file://")
		if !filepath.IsAbs(repoURL) {
			return "", fmt.Errorf("local repository reference rejected")
		}
		repoURL = filepath.Clean(repoURL)
		allowedBase := filepath.Clean(os.TempDir())
		if repoURL != allowedBase && !strings.HasPrefix(repoURL, allowedBase+string(os.PathSeparator)) {
			return "", fmt.Errorf("local repository reference rejected")
		}
		return repoURL, nil
	}
	if !validRepoName(payload.Repository.FullName) {
		return "", fmt.Errorf("invalid repository full_name")
	}
	allowedRepo, ok, err := s.allowedRepoName(ctx, payload.Repository.FullName)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("repository is not allowed")
	}
	return "https://github.com/" + allowedRepo + ".git", nil
}

func sanitizeHost(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	var b strings.Builder
	lastDash := false
	for _, r := range value {
		isAllowed := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if isAllowed {
			b.WriteRune(r)
			lastDash = false
			continue
		}
		if !lastDash {
			b.WriteByte('-')
			lastDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "app"
	}
	return out
}

func normalizeDomain(value string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(value)), ".")
}

func validDNSName(value string) bool {
	if value == "" || len(value) > 253 || strings.ContainsAny(value, "*:/\\") {
		return false
	}
	labels := strings.Split(value, ".")
	for _, label := range labels {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return false
		}
		for _, r := range label {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
				continue
			}
			return false
		}
	}
	return true
}

func (s *Server) authorizeAdmin(w http.ResponseWriter, r *http.Request) bool {
	if constantTimeTokenEqual(bearerToken(r), s.cfg.AdminToken) {
		return true
	}
	writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid admin token"})
	return false
}

func (s *Server) authorizeLocalhostOrAdmin(w http.ResponseWriter, r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		ip := net.ParseIP(host)
		if ip != nil && ip.IsLoopback() {
			return true
		}
	}
	return s.authorizeAdmin(w, r)
}

func constantTimeTokenEqual(got string, want string) bool {
	// Empty configured tokens fail closed, and non-empty comparisons avoid
	// leaking which byte failed first.
	if got == "" || want == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func bearerToken(r *http.Request) string {
	header := r.Header.Get("Authorization")
	if !strings.HasPrefix(header, "Bearer ") {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
}

func readJSON(r *http.Request, target interface{}) error {
	defer func() { _ = r.Body.Close() }()
	decoder := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	return decoder.Decode(target)
}

func writeJSON(w http.ResponseWriter, status int, value interface{}) {
	// The length lets agents notice a response that was cut off.
	body, err := json.Marshal(value)
	if err != nil {
		log.Printf("encode response: %v", err)
		status, body = http.StatusInternalServerError, []byte(`{"error":"Internal Server Error"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func writeError(w http.ResponseWriter, status int, err error) {
	if status >= http.StatusInternalServerError {
		log.Printf("http %d: %v", status, err)
		writeJSON(w, status, map[string]string{"error": http.StatusText(status)})
		return
	}
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

type deploymentView struct {
	ID                 int64      `json:"id"`
	AppName            string     `json:"app_name"`
	RepoURL            string     `json:"repo_url"`
	CommitSHA          string     `json:"commit_sha"`
	Branch             string     `json:"branch"`
	Status             string     `json:"status"`
	AssignedAgentID    string     `json:"assigned_agent_id"`
	Host               string     `json:"host"`
	TargetPort         int        `json:"target_port"`
	ActiveDeploymentID int64      `json:"active_deployment_id,omitempty"`
	ActiveStatus       string     `json:"active_status,omitempty"`
	Domains            []string   `json:"domains,omitempty"`
	DataWorker         string     `json:"data_worker,omitempty"`
	DataDirectory      string     `json:"data_directory,omitempty"`
	HealthStatus       string     `json:"health_status,omitempty"`
	HealthReason       string     `json:"health_reason,omitempty"`
	HealthCheckedAt    *time.Time `json:"health_checked_at,omitempty"`
	HealthUpdatedAt    *time.Time `json:"health_updated_at,omitempty"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`
}

type repoView struct {
	Repo            string `json:"repo"`
	Source          string `json:"source"`
	HasCredential   bool   `json:"has_credential"`
	CredentialScope string `json:"credential_scope,omitempty"`
}

func methodNotAllowed(w http.ResponseWriter) {
	writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
}

type githubPushPayload struct {
	Ref        string `json:"ref"`
	After      string `json:"after"`
	Repository struct {
		CloneURL string `json:"clone_url"`
		HTMLURL  string `json:"html_url"`
		URL      string `json:"url"`
		FullName string `json:"full_name"`
	} `json:"repository"`
}

type manualDeploymentCreateRequest struct {
	Repo      string `json:"repo"`
	Branch    string `json:"branch"`
	CommitSHA string `json:"commit_sha"`
}

type repoAllowRequest struct {
	Repo string `json:"repo"`
}

type agentRegisterRequest struct {
	ID             string  `json:"id"`
	Hostname       string  `json:"hostname"`
	CPUCapacity    float64 `json:"cpu_capacity"`
	MemoryCapacity int64   `json:"memory_capacity"`
	CPUUsed        float64 `json:"cpu_used"`
	MemoryUsed     int64   `json:"memory_used"`
}

type agentHeartbeatRequest struct {
	// TaskID is the task in progress, or 0.
	TaskID     int64   `json:"task_id"`
	CPUUsed    float64 `json:"cpu_used"`
	MemoryUsed int64   `json:"memory_used"`
}

type taskEventRequest struct {
	Level     string `json:"level"`
	Message   string `json:"message"`
	RequestID string `json:"request_id"`
}

type taskCompleteRequest struct {
	Status    string `json:"status"`
	Message   string `json:"message"`
	RequestID string `json:"request_id"`
	// The agent reports these for its own logs. Routes always use the port that the control plane assigned.
	PID  int `json:"pid"`
	Port int `json:"port"`
}

type secretPutRequest struct {
	// Repo is needed only before the first deployment, to say which repository the app belongs to.
	Repo  string `json:"repo"`
	Value string `json:"value"`
}

type repoCredentialPutRequest struct {
	Token string `json:"token"`
}
