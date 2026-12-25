package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"

	"forge/control-plane/internal/store"
)

// customDomain normalizes a domain that an operator gives to an app. The names below the base domain are left out, because each of them already belongs to the app of that name.
func (s *Server) customDomain(value string) (string, error) {
	domain, base := normalizeDomain(value), normalizeDomain(s.cfg.BaseDomain)
	top := domain[strings.LastIndex(domain, ".")+1:]
	if !validDNSName(domain) || top == domain || strings.Trim(top, "0123456789") == "" {
		return "", errors.New("not a full domain name; write names with other letters in their xn-- form")
	}
	if domain == base || strings.HasSuffix(domain, "."+base) {
		return "", errors.New("names under " + base + " belong to the apps with those names")
	}
	return domain, nil
}

// handleAppDomains lists, adds and removes the additional domains of an app. Only the operator can do this: a manifest could claim the domain of someone else.
func (s *Server) handleAppDomains(w http.ResponseWriter, r *http.Request, app string, value string) {
	ctx := r.Context()
	var err error
	switch {
	case r.Method == http.MethodGet && value == "":
	case (r.Method == http.MethodPut || r.Method == http.MethodDelete) && value != "":
		domain, invalid := s.customDomain(value)
		if invalid != nil {
			writeError(w, http.StatusBadRequest, invalid)
			return
		}
		if r.Method == http.MethodPut {
			err = s.store.AddDomain(ctx, app, domain)
		} else {
			err = s.store.RemoveDomain(ctx, app, domain)
		}
	default:
		methodNotAllowed(w)
		return
	}
	switch {
	case errors.Is(err, store.ErrNoDomain):
		writeError(w, http.StatusNotFound, err)
		return
	case errors.Is(err, store.ErrDomainTaken), errors.Is(err, store.ErrAppUnclaimed):
		writeError(w, http.StatusConflict, err)
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if r.Method != http.MethodGet {
		// The change is stored. If Caddy does not answer, the control loop tries again.
		if err := s.syncRoutes(context.WithoutCancel(ctx)); err != nil {
			log.Printf("route sync: %v", err)
		}
	}
	domains, err := s.store.Domains(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"app": app, "domains": append([]string{}, domains[app]...)})
}
