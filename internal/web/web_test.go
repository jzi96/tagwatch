package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"tagwatch/internal/config"
	"tagwatch/internal/monitor"
)

type registryStub struct{}

func (registryStub) Tags(context.Context, name.Repository) ([]string, error) {
	return []string{"1.0.0"}, nil
}
func (registryStub) Digest(context.Context, name.Repository, string) (string, error) {
	return "<script>alert(1)</script>", nil
}
func (registryStub) ConfigDigest(context.Context, name.Repository, string, v1.Platform) (string, error) {
	return "", nil
}

func TestPageAndHealth(t *testing.T) {
	cfg := config.Config{Interval: "1h", Timeout: "5s", HistoryDays: 30, StateFile: filepath.Join(t.TempDir(), "state.json"), Repositories: []config.Repository{{Image: "alpine"}}}
	m, err := monitor.New(cfg, registryStub{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	handler := Handler(m)
	for path, want := range map[string]int{"/": 200, "/healthz": 200, "/missing": 404} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != want {
			t.Fatalf("%s: %d", path, w.Code)
		}
		if path == "/" && (!strings.Contains(w.Body.String(), "Waiting for the first successful check") || w.Header().Get("Content-Security-Policy") == "") {
			t.Fatal("missing baseline message/security header")
		}
	}
	// Template must escape untrusted registry/runtime values, even inside details.
	var b strings.Builder
	err = view.Execute(&b, monitor.Report{Repositories: []monitor.RepositoryReport{{Image: "<script>alert(1)</script>", History: []monitor.Event{{Tag: "1.0.0", Digest: "<script>evil</script>"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.String(), "<script>") || !strings.Contains(b.String(), "&lt;script&gt;") {
		t.Fatal("unescaped dynamic data")
	}
}

func TestRepositoryCheckStatus(t *testing.T) {
	for _, tt := range []struct {
		name        string
		initialized bool
		checkError  string
		want        string
	}{
		{"pending", false, "", "Awaiting baseline"},
		{"checked", true, "", "Checked"},
		{"failed_after_success", true, "registry unavailable", "Check failed"},
		{"failed_before_baseline", false, "registry unavailable", "Check failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var b strings.Builder
			err := view.Execute(&b, monitor.Report{Repositories: []monitor.RepositoryReport{{
				Image: "alpine", Initialized: tt.initialized, Error: tt.checkError,
			}}})
			if err != nil {
				t.Fatal(err)
			}
			body := b.String()
			for _, status := range []string{"Awaiting baseline", "Checked", "Check failed"} {
				if got := strings.Contains(body, ">"+status+"</span>"); got != (status == tt.want) {
					t.Errorf("badge %q present = %v; want badge %q", status, got, tt.want)
				}
			}
			if tt.checkError != "" && !strings.Contains(body, `role="alert">Check failed; showing previous successful results. registry unavailable`) {
				t.Fatal("check failure details must remain visible")
			}
			if got := strings.Contains(body, "Waiting for the first successful check"); got == tt.initialized {
				t.Fatal("baseline message does not reflect initialization")
			}
		})
	}
}

func TestRegistryLinkRendered(t *testing.T) {
	var b strings.Builder
	err := view.Execute(&b, monitor.Report{Repositories: []monitor.RepositoryReport{
		{Image: "janzi/tagwatch", RegistryURL: "https://hub.docker.com/r/janzi/tagwatch", RegistryLabel: "Docker Hub", Initialized: true},
		{Image: "alpine", Initialized: true},
	}})
	if err != nil {
		t.Fatal(err)
	}
	body := b.String()
	for _, want := range []string{
		`href="https://hub.docker.com/r/janzi/tagwatch"`,
		`target="_blank"`,
		`rel="noopener noreferrer"`,
		">Docker Hub <",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q", want)
		}
	}
	// Repositories without a known registry UI must not render a link.
	if got := strings.Count(body, `class="registry-link"`); got != 1 {
		t.Fatalf("registry links rendered = %d; want 1", got)
	}
}

func TestUpdateSummarySection(t *testing.T) {
	var b strings.Builder
	err := view.Execute(&b, monitor.Report{
		Summaries:    []monitor.RepoSummary{{Image: "alpine", Anchor: "repo-index-docker-io-library-alpine", Latest: "2.0.0", Count: 2}},
		Repositories: []monitor.RepositoryReport{{Image: "alpine", Anchor: "repo-index-docker-io-library-alpine", Initialized: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	body := b.String()
	for _, want := range []string{
		`id="repo-index-docker-io-library-alpine"`,
		"Latest: <code>2.0.0</code>",
		">2 newer versions<",
		`href="#repo-index-docker-io-library-alpine"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q", want)
		}
	}
}

func TestUpdateSummaryHiddenWithoutRepositories(t *testing.T) {
	var b strings.Builder
	if err := view.Execute(&b, monitor.Report{Summaries: []monitor.RepoSummary{{Image: "alpine", Latest: "2.0.0", Count: 1}}}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.String(), `<ul class="update-list">`) {
		t.Fatal("summary must not render without repositories")
	}
}

func TestReportWithoutRepositories(t *testing.T) {
	var b strings.Builder
	if err := view.Execute(&b, monitor.Report{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "No repositories configured.") || strings.Contains(b.String(), `class="repository"`) {
		t.Fatal("empty report should explain the missing repositories without rendering a repository card")
	}
}
