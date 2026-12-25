package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"forge/control-plane/internal/store"
)

// commitStatusWindow limits how long a state is still worth reporting.
const commitStatusWindow = time.Hour

// githubClient does not follow redirects, which would take the token along on the same host and end as a GET.
var githubClient = &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// commitStatusLoop runs beside the control loop, so that a slow or unreachable GitHub never delays a deployment.
func (s *Server) commitStatusLoop(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.SchedulerTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if err := s.reportCommitStatuses(ctx, time.Now()); err != nil && ctx.Err() == nil {
			log.Printf("commit status: %v", err)
		}
	}
}

func (s *Server) reportCommitStatuses(ctx context.Context, now time.Time) error {
	due, err := s.store.DueCommitStatuses(ctx, now, now.Add(-commitStatusWindow))
	if err != nil {
		return err
	}
	for _, status := range due {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		sent, err := s.sendCommitStatus(ctx, status)
		if err != nil {
			log.Printf("commit status of deployment %d: %v", status.Deployment.ID, err)
		}
		if sent {
			err = s.store.CommitStatusSent(ctx, status.Deployment.ID, status.State)
		} else {
			err = s.store.PostponeCommitStatus(ctx, status.Deployment.ID)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// sendCommitStatus tells GitHub about one deployment. Without a credential for the repository there is nothing to send. The reason of a failure is left out, because it can quote the output of the app and the repository may be public.
func (s *Server) sendCommitStatus(ctx context.Context, status store.CommitStatus) (bool, error) {
	d := status.Deployment
	repo := repoFullNameFromURL(d.RepoURL)
	if repo == "" || !validCommitSHA(d.CommitSHA) {
		return false, nil
	}
	token, err := s.resolveRepoToken(ctx, repo)
	if err != nil || token == "" {
		return false, err
	}
	what := map[string]string{"pending": "is in progress", "success": "is running", "failure": "failed", "error": "was stopped before it ran"}[status.State]
	report := map[string]string{"state": status.State, "context": "forge/" + d.AppName, "description": fmt.Sprintf("Deployment %d %s", d.ID, what)}
	if status.State == "success" {
		report["target_url"] = "https://" + d.Host
	}
	body, err := json.Marshal(report)
	if err != nil {
		return false, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.GitHubAPIURL+"/repos/"+repo+"/statuses/"+d.CommitSHA, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", "forge-control-plane")
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	response, err := githubClient.Do(request)
	if err != nil {
		return false, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
	_ = response.Body.Close()
	switch response.StatusCode {
	case http.StatusCreated:
		return true, nil
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return false, fmt.Errorf("GitHub answered %d; the credential of %s needs write access to commit statuses", response.StatusCode, repo)
	}
	return false, fmt.Errorf("GitHub answered %d", response.StatusCode)
}
