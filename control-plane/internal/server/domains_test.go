package server

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"forge/control-plane/internal/store"
)

func (w *worker) domain(method string, app string, domain string) int {
	return doJSON(w.handler, method, "/api/v1/apps/"+app+"/domains/"+domain, "", "admin-token").Code
}

func (w *worker) certificate(domain string) int {
	return doJSON(w.handler, http.MethodGet, "/api/v1/tls/ask?domain="+domain, "", "").Code
}

func TestDomainLeadsToTheAppThatRuns(t *testing.T) {
	t.Parallel()
	caddy := newCaddyAdminMock(t, false)
	w := newWorker(t, caddy.URL())
	if code := w.domain(http.MethodPut, "app", "example.org"); code != http.StatusConflict {
		t.Fatalf("a domain for an app that does not exist gave %d", code)
	}
	w.push()
	if code := w.domain(http.MethodPut, "app", "Example.org."); code != http.StatusOK {
		t.Fatalf("adding a domain gave %d", code)
	}
	if code := w.certificate("example.org"); code != http.StatusForbidden {
		t.Fatalf("a certificate before the app runs gave %d", code)
	}
	w.complete(w.take("build").ID, "succeeded")
	w.complete(w.take("run").ID, "succeeded")
	if body := string(caddy.LastLoadBody()); !strings.Contains(body, `"host":["app.nforge.space","example.org"]`) {
		t.Fatalf("no route for the domain: %s", body)
	}
	if code := w.certificate("example.org"); code != http.StatusOK {
		t.Fatalf("a certificate for the running app gave %d", code)
	}
	if code := w.certificate("www.example.org"); code != http.StatusForbidden {
		t.Fatalf("a certificate for a name nobody added gave %d", code)
	}
	if view := doJSON(w.handler, http.MethodGet, "/api/v1/apps", "", "admin-token").Body.String(); !strings.Contains(view, `"domains":["example.org"]`) {
		t.Fatalf("the list of apps does not show the domain: %s", view)
	}

	// Adding and removing one changes the route at once.
	if code := w.domain(http.MethodPut, "app", "www.example.org"); code != http.StatusOK || !strings.Contains(string(caddy.LastLoadBody()), `"www.example.org"`) {
		t.Fatalf("adding a second domain gave %d", code)
	}
	if code := w.domain(http.MethodDelete, "app", "example.org"); code != http.StatusOK || strings.Contains(string(caddy.LastLoadBody()), `"example.org"`) {
		t.Fatalf("removing a domain gave %d", code)
	}
	if code := w.domain(http.MethodDelete, "app", "example.org"); code != http.StatusNotFound {
		t.Fatalf("removing it again gave %d", code)
	}
}

func TestDomainHasOneOwnerUntilTheAppIsReleased(t *testing.T) {
	t.Parallel()
	w := newWorker(t, "")
	ctx := context.Background()
	for _, app := range []string{"one", "two"} {
		if err := w.st.ClaimApp(ctx, app, "example/"+app); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []struct {
		app  string
		code int
	}{{"one", http.StatusOK}, {"one", http.StatusOK}, {"two", http.StatusConflict}} {
		if code := w.domain(http.MethodPut, want.app, "example.org"); code != want.code {
			t.Fatalf("%s got %d, want %d", want.app, code, want.code)
		}
	}
	if code := w.domain(http.MethodDelete, "two", "example.org"); code != http.StatusNotFound {
		t.Fatalf("removing the domain of another app gave %d", code)
	}
	if err := w.st.ReleaseApp(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	if err := w.st.AddDomain(ctx, "two", "example.org"); err != nil {
		t.Fatalf("the domain of a released app is not free: %v", err)
	}
	if domains, err := w.st.Domains(ctx); err != nil || !slices.Equal(domains["two"], []string{"example.org"}) || len(domains) != 1 {
		t.Fatalf("%v %v", domains, err)
	}
	if err := w.st.AddDomain(ctx, "three", "example.net"); err != store.ErrAppUnclaimed {
		t.Fatal(err)
	}
}

func TestDomainsThatCannotBeAdded(t *testing.T) {
	t.Parallel()
	w := newWorker(t, "")
	w.push()
	for _, domain := range []string{"nforge.space", "admin.nforge.space", "a.b.nforge.space", "localhost", "192.0.2.1", "*.example.org", "exa_mple.org", "bücher.example", "example.org:443", "-a.example.org"} {
		if code := w.domain(http.MethodPut, "app", domain); code != http.StatusBadRequest {
			t.Errorf("%s gave %d", domain, code)
		}
	}
	if res := doJSON(w.handler, http.MethodPut, "/api/v1/apps/app/domains/example.org", "", "agent-token"); res.Code != http.StatusUnauthorized {
		t.Errorf("without the admin token: %d", res.Code)
	}
}
