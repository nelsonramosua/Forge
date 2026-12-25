package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"syscall"

	"forge/control-plane/internal/forgeyaml"
	"forge/control-plane/internal/store"
)

const maxManifestBytes = 64 << 10

// webhookSecret derives the secret of one repository from the configured one, so that a repository's administrators can only sign events for that repository.
func (s *Server) webhookSecret(repoFullName string) string {
	mac := hmac.New(sha256.New, []byte(s.cfg.WebhookSecret))
	mac.Write([]byte("forge-webhook:" + strings.ToLower(repoFullName)))
	return hex.EncodeToString(mac.Sum(nil))
}

// readManifest reads a small regular file. The path is inside a clone, where a link could lead to an endless device or to a file of this host.
func readManifest(path string) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) // #nosec G304 -- the caller builds this path inside a fresh clone.
	if errors.Is(err, syscall.ELOOP) {
		return nil, fmt.Errorf("it must be a regular file, not a link")
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("it must be a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxManifestBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxManifestBytes {
		return nil, fmt.Errorf("it is larger than %d KiB", maxManifestBytes>>10)
	}
	return data, nil
}

func writeDeploymentError(w http.ResponseWriter, err error) {
	status := http.StatusBadRequest
	switch {
	case errors.Is(err, errReservedName):
		status = http.StatusForbidden
	case errors.Is(err, store.ErrAppOwned):
		status = http.StatusConflict
	}
	writeError(w, status, err)
}

// ownsAppName checks a queued deployment again, because its app name may have been released and claimed by another repository since. Only local test repositories have no name to compare.
func (s *Server) ownsAppName(ctx context.Context, deployment store.Deployment) (bool, error) {
	owner, ok, err := s.store.AppOwner(ctx, deployment.AppName)
	if err != nil || !ok {
		return false, err
	}
	repo := repoFullNameFromURL(deployment.RepoURL)
	if repo == "" {
		return s.cfg.AllowLocalRepos, nil
	}
	return strings.EqualFold(owner, repo), nil
}

// claimAppForSecret lets an operator store secrets before the first deployment. It writes the response when it returns false.
func (s *Server) claimAppForSecret(w http.ResponseWriter, r *http.Request, appName string, repo string) bool {
	if !forgeyaml.ValidName(appName) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid app name"})
		return false
	}
	repoFullName, ok, err := s.allowedRepoName(r.Context(), strings.TrimSpace(repo))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return false
	}
	if !ok {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "repository is not allowed"})
		return false
	}
	err = s.validateReservedName(appName, repoFullName)
	if err == nil {
		err = s.store.ClaimApp(r.Context(), appName, repoFullName)
	}
	switch {
	case errors.Is(err, errReservedName), errors.Is(err, store.ErrAppOwned):
		writeDeploymentError(w, err)
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
	}
	return err == nil
}

// dataDirectory returns where the data of an app is, relative to the data root of its worker.
func dataDirectory(app string, data store.AppData) string {
	return fmt.Sprintf("%s/%d", sanitizeHost(app), data.Volume)
}

func (s *Server) handleAppData(w http.ResponseWriter, r *http.Request, appName string) {
	var data store.AppData
	var err error
	switch r.Method {
	case http.MethodGet:
		var found bool
		if data, found, err = s.store.AppData(r.Context(), appName); err == nil && !found {
			err = store.ErrNoData
		}
	case http.MethodDelete:
		data, err = s.store.ForgetAppData(r.Context(), appName)
	default:
		methodNotAllowed(w)
		return
	}
	switch {
	case errors.Is(err, store.ErrNoData):
		writeError(w, http.StatusNotFound, err)
	case errors.Is(err, store.ErrAppActive):
		writeError(w, http.StatusConflict, err)
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
	default:
		writeJSON(w, http.StatusOK, map[string]interface{}{"app": appName, "worker": data.AgentID, "volume": data.Volume, "directory": dataDirectory(appName, data)})
	}
}

func (s *Server) handleAppRelease(w http.ResponseWriter, r *http.Request, appName string) {
	if r.Method != http.MethodDelete {
		methodNotAllowed(w)
		return
	}
	err := s.store.ReleaseApp(r.Context(), appName)
	switch {
	case errors.Is(err, store.ErrAppUnclaimed):
		http.NotFound(w, r)
	case errors.Is(err, store.ErrAppActive):
		writeError(w, http.StatusConflict, err)
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
	default:
		writeJSON(w, http.StatusOK, map[string]string{"status": "released"})
	}
}
