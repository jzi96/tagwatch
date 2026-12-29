package monitor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"

	"tagwatch/internal/config"
	"tagwatch/internal/docker"
)

type fakeRegistry struct {
	mu           sync.Mutex
	tags         map[string]string
	fail         string
	flaky        map[string]int
	throttle     string
	requests     []string
	configDigest string
	platform     v1.Platform
	configCalls  int
}

func (f *fakeRegistry) Tags(ctx context.Context, repo name.Repository) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for tag := range f.tags {
		out = append(out, tag)
	}
	return out, nil
}
func (f *fakeRegistry) Digest(ctx context.Context, repo name.Repository, tag string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, tag)
	if tag == f.throttle {
		return "", throttledError{}
	}
	if tag == f.fail && (f.flaky == nil || f.flaky[tag] > 0) {
		if f.flaky != nil {
			f.flaky[tag]--
		}
		return "", errors.New("registry unavailable")
	}
	return f.tags[tag], nil
}

type throttledError struct{}

func (throttledError) Error() string      { return "registry throttled" }
func (throttledError) RetryAt() time.Time { return time.Time{} }

func (f *fakeRegistry) ConfigDigest(ctx context.Context, repo name.Repository, tag string, p v1.Platform) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.platform = p
	f.configCalls++
	return f.configDigest, nil
}

func (f *fakeRegistry) requested() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

func (f *fakeRegistry) resetRequests() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = nil
}

type fakeRuntime struct {
	containers []docker.Container
	err        error
	calls      *int
}

func (f fakeRuntime) Running(context.Context) ([]docker.Container, error) {
	// Poll inspects Docker once per cycle, so this counter needs no locking.
	if f.calls != nil {
		*f.calls++
	}
	return f.containers, f.err
}

func testConfig(t *testing.T) config.Config {
	t.Helper()
	return config.Config{
		Listen: ":8080", Interval: "1h", Timeout: "10s", StateFile: filepath.Join(t.TempDir(), "state.json"), HistoryDays: 30,
		Repositories: []config.Repository{{Image: "alpine"}},
	}
}
func getReport(m *Monitor) Report {
	var r Report
	m.View(func(got Report) { r = got })
	return r
}

func TestBaselineChangesRestartAndFailure(t *testing.T) {
	cfg := testConfig(t)
	f := &fakeRegistry{tags: map[string]string{"1.0.0": "a", "nightly": "ignored"}}
	m, err := New(cfg, f, nil)
	if err != nil {
		t.Fatal(err)
	}
	m.Poll(context.Background())
	r := getReport(m).Repositories[0]
	if !r.Initialized || len(r.History) != 0 || r.TagCount != 1 {
		t.Fatalf("baseline: %+v", r)
	}
	f.tags = map[string]string{"1.0.0": "b", "1.1.0": "c"}
	m.Poll(context.Background())
	r = getReport(m).Repositories[0]
	if len(r.History) != 2 {
		t.Fatalf("changes: %+v", r)
	}
	for _, e := range r.History {
		if e.Tag == "1.0.0" && (e.Kind != "digest changed" || e.Previous != "a" || e.Digest != "b") {
			t.Fatalf("digest event: %+v", e)
		}
	}
	m, err = New(cfg, f, nil)
	if err != nil {
		t.Fatal(err)
	}
	m.Poll(context.Background())
	if len(getReport(m).Repositories[0].History) != 2 {
		t.Fatal("history lost or repeated on restart")
	}
	f.tags = map[string]string{"1.0.0": "bad", "1.2.0": "d"}
	f.fail = "1.2.0"
	m.Poll(context.Background())
	r = getReport(m).Repositories[0]
	if r.Error == "" || len(r.History) != 2 {
		t.Fatalf("failure report: %+v", r)
	}
	s, err := LoadState(cfg.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	if s.Repositories[r.Canonical].Tags["1.0.0"] != "b" {
		t.Fatal("partial failure advanced baseline")
	}
	f.fail = ""
	m.Poll(context.Background())
	s, err = LoadState(cfg.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Repositories["index.docker.io/library/alpine"].History) != 4 {
		t.Fatal("successful retry did not record changes")
	}
	// The persisted chain keeps both 1.0.0 digest changes; the report shows one row per tag.
	if len(getReport(m).Repositories[0].History) != 3 {
		t.Fatalf("report rows: %+v", getReport(m).Repositories[0].History)
	}
}

func TestReportCollapsesRepeatedDigestChanges(t *testing.T) {
	cfg := testConfig(t)
	f := &fakeRegistry{tags: map[string]string{"1.0.0": "a"}}
	m, err := New(cfg, f, nil)
	if err != nil {
		t.Fatal(err)
	}
	m.Poll(context.Background())
	for _, digest := range []string{"b", "c"} {
		f.tags["1.0.0"] = digest
		m.Poll(context.Background())
	}
	row := getReport(m).Repositories[0]
	if len(row.History) != 1 {
		t.Fatalf("duplicate rows: %+v", row.History)
	}
	if row.History[0].Kind != "digest changed" || row.History[0].Previous != "b" || row.History[0].Digest != "c" {
		t.Fatalf("stale event shown: %+v", row.History[0])
	}
	s, err := LoadState(cfg.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Repositories[row.Canonical].History) != 2 {
		t.Fatalf("audit chain lost: %+v", s.Repositories[row.Canonical].History)
	}
}

func TestDeployedChangesDisappear(t *testing.T) {
	cfg := testConfig(t)
	p := v1.Platform{OS: "linux", Architecture: "amd64"}
	f := &fakeRegistry{tags: map[string]string{"v1.0.0": "a"}, configDigest: "sha256:current"}
	m, err := New(cfg, f, fakeRuntime{containers: []docker.Container{
		{Name: "app", Image: "alpine:v1.0.0", Repo: "index.docker.io/library/alpine", Tag: "v1.0.0", ImageID: "sha256:current", Platform: p},
	}})
	if err != nil {
		t.Fatal(err)
	}
	m.Poll(context.Background())
	f.tags["v1.1.0"] = "b"
	m.Poll(context.Background())
	row := getReport(m).Repositories[0]
	if len(row.History) != 1 || row.History[0].Tag != "v1.1.0" {
		t.Fatalf("pending update hidden: %+v", row.History)
	}

	// Deployed on every container: the entry vanishes, although state keeps it.
	m, err = New(cfg, f, fakeRuntime{containers: []docker.Container{
		{Name: "app", Image: "alpine:v1.1.0", Repo: "index.docker.io/library/alpine", Tag: "v1.1.0", ImageID: "sha256:current", Platform: p},
	}})
	if err != nil {
		t.Fatal(err)
	}
	m.Poll(context.Background())
	if len(getReport(m).Repositories[0].History) != 0 {
		t.Fatalf("applied update still listed: %+v", getReport(m).Repositories[0].History)
	}

	// A canary container lagging behind keeps the update visible.
	m, err = New(cfg, f, fakeRuntime{containers: []docker.Container{
		{Name: "app", Image: "alpine:v1.1.0", Repo: "index.docker.io/library/alpine", Tag: "v1.1.0", ImageID: "sha256:current", Platform: p},
		{Name: "canary", Image: "alpine:v1.0.0", Repo: "index.docker.io/library/alpine", Tag: "v1.0.0", ImageID: "sha256:current", Platform: p},
	}})
	if err != nil {
		t.Fatal(err)
	}
	m.Poll(context.Background())
	row = getReport(m).Repositories[0]
	if len(row.History) != 1 || row.History[0].Tag != "v1.1.0" {
		t.Fatalf("lagging container hid the update: %+v", row.History)
	}
}

func TestNonSemverDeployedTagDisappears(t *testing.T) {
	cfg := testConfig(t)
	cfg.Repositories[0].SemverOnly = func() *bool { v := false; return &v }()
	p := v1.Platform{OS: "linux", Architecture: "amd64"}
	f := &fakeRegistry{tags: map[string]string{"latest": "a"}, configDigest: "sha256:old"}
	m, err := New(cfg, f, fakeRuntime{containers: []docker.Container{
		{Name: "app", Image: "alpine:latest", Repo: "index.docker.io/library/alpine", Tag: "latest", ImageID: "sha256:old", Platform: p},
	}})
	if err != nil {
		t.Fatal(err)
	}
	m.Poll(context.Background())

	// Upstream rebuilt the mutable tag; the container still runs the old content.
	f.tags["latest"] = "b"
	f.configDigest = "sha256:new"
	m.Poll(context.Background())
	row := getReport(m).Repositories[0]
	if len(row.History) != 1 || !strings.Contains(row.Running[0].Status, "different image content") {
		t.Fatalf("rebuilt mutable tag hidden: %+v", row)
	}

	// The container is rebuilt from the same tag name, so the change is deployed.
	m, err = New(cfg, f, fakeRuntime{containers: []docker.Container{
		{Name: "app", Image: "alpine:latest", Repo: "index.docker.io/library/alpine", Tag: "latest", ImageID: "sha256:new", Platform: p},
	}})
	if err != nil {
		t.Fatal(err)
	}
	m.Poll(context.Background())
	if len(getReport(m).Repositories[0].History) != 0 {
		t.Fatalf("rebuilt tag change still listed: %+v", getReport(m).Repositories[0].History)
	}
}

func TestRetentionAndReappearance(t *testing.T) {
	now := time.Now().UTC()
	s := RepositoryState{}
	s.Apply(map[string]string{"1.0.0": "a"}, now, 24*time.Hour)
	s.Apply(map[string]string{"1.0.0": "b"}, now.Add(time.Hour), 24*time.Hour)
	s.Apply(map[string]string{"1.0.0": "b"}, now.Add(26*time.Hour), 24*time.Hour)
	if len(s.History) != 0 {
		t.Fatal("expired event retained")
	}
	s.Apply(map[string]string{}, now.Add(27*time.Hour), 24*time.Hour)
	s.Apply(map[string]string{"1.0.0": "b"}, now.Add(28*time.Hour), 24*time.Hour)
	if len(s.History) != 1 || s.History[0].Kind != "new tag" {
		t.Fatal("reappearing tag should be newly observed")
	}
}

func TestOlderSemverTagsAreNotObservedAsNew(t *testing.T) {
	now := time.Now().UTC()
	s := RepositoryState{}
	s.Apply(map[string]string{"2.16.0": "a"}, now, 24*time.Hour)
	s.Apply(map[string]string{
		"2.1.0":  "b",
		"2.16.0": "a",
		"2.17.0": "c",
	}, now.Add(time.Hour), 24*time.Hour)
	if len(s.History) != 1 || s.History[0].Tag != "2.17.0" {
		t.Fatalf("history: %+v", s.History)
	}

	s = RepositoryState{
		Initialized: true,
		Tags:        map[string]string{"2.16.0": "a", "2.17.0": "c"},
		History: []Event{
			{Tag: "2.1.0", Kind: "new tag", Detected: now},
			{Tag: "2.16.0", Kind: "new tag", Detected: now},
			{Tag: "2.17.0", Kind: "digest changed", Detected: now},
		},
	}
	s.Apply(map[string]string{"2.16.0": "a", "2.17.0": "c"}, now.Add(2*time.Hour), 24*time.Hour)
	if len(s.History) != 1 || s.History[0].Kind != "digest changed" || !s.SemverHistoryMigrated {
		t.Fatalf("legacy history not migrated: %+v", s.History)
	}
}

func TestStateValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	for _, data := range []string{"{", "{}", `{"version":2,"repositories":{}}`, `{"version":1,"repositories":{"r":null}}`} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadState(path); err == nil {
			t.Fatalf("accepted %s", data)
		}
		got, _ := os.ReadFile(path)
		if string(got) != data {
			t.Fatal("invalid state overwritten")
		}
	}
}

func TestPersistenceFailureDoesNotAdvance(t *testing.T) {
	cfg := testConfig(t)
	f := &fakeRegistry{tags: map[string]string{"1.0.0": "a"}}
	m, err := New(cfg, f, nil)
	if err != nil {
		t.Fatal(err)
	}
	m.Poll(context.Background())
	f.tags["1.0.0"] = "b"
	good := m.cfg.StateFile
	m.cfg.StateFile = filepath.Join(good, "impossible.json") // Parent is a regular file.
	m.Poll(context.Background())
	if getReport(m).StateError == "" {
		t.Fatal("write error not shown")
	}
	if m.state.Repositories["index.docker.io/library/alpine"].Tags["1.0.0"] != "a" {
		t.Fatal("failed write advanced in-memory baseline")
	}
	m.cfg.StateFile = good
	m.Poll(context.Background())
	if len(getReport(m).Repositories[0].History) != 1 {
		t.Fatal("retry lost event")
	}
}

func TestRunningVersionsAndPlatform(t *testing.T) {
	cfg := testConfig(t)
	p := v1.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"}
	f := &fakeRegistry{tags: map[string]string{"1.9.0": "x", "1.10.0": "y", "2.0.0-rc.1": "z"}, configDigest: "sha256:old"}
	rt := fakeRuntime{containers: []docker.Container{
		{Name: "mail", Image: "alpine:1.9.0", Repo: "index.docker.io/library/alpine", Tag: "1.9.0", ImageID: "sha256:old", Platform: p},
		{Name: "unrelated", Repo: "index.docker.io/library/other"},
	}}
	m, err := New(cfg, f, rt)
	if err != nil {
		t.Fatal(err)
	}
	m.Poll(context.Background())
	row := getReport(m).Repositories[0]
	if len(row.Running) != 1 || !reflect.DeepEqual(row.Running[0].Updates, []string{"1.10.0"}) {
		t.Fatalf("%+v", row.Running)
	}
	if !reflect.DeepEqual(f.platform, p) || !strings.Contains(row.Running[0].Status, "matches running") {
		t.Fatal("wrong platform/content comparison")
	}
	f.tags["1.9.0"] = "x2" // A rebuilt tag points to a new manifest.
	f.configDigest = "sha256:new"
	m.Poll(context.Background())
	if !strings.Contains(getReport(m).Repositories[0].Running[0].Status, "different image content") {
		t.Fatal("moved running tag not detected")
	}
}

func TestRuntimeFailureIsVisible(t *testing.T) {
	cfg := testConfig(t)
	m, err := New(cfg, &fakeRegistry{tags: map[string]string{}}, fakeRuntime{err: errors.New("permission denied")})
	if err != nil {
		t.Fatal(err)
	}
	m.Poll(context.Background())
	if !strings.Contains(getReport(m).DockerStatus, "permission denied") {
		t.Fatal("runtime failure hidden")
	}
}

func TestNewerAndConfiguredBaseline(t *testing.T) {
	cfg := testConfig(t)
	cfg.Repositories[0].Baseline = "v1.9.0"
	f := &fakeRegistry{tags: map[string]string{"v1.9.0": "a", "1.10.0": "b", "2.0.0": "c", "2.0.0-rc.1": "d"}}
	m, err := New(cfg, f, nil)
	if err != nil {
		t.Fatal(err)
	}
	m.Poll(context.Background())
	if !reflect.DeepEqual(getReport(m).Repositories[0].Updates, []string{"2.0.0", "1.10.0"}) {
		t.Fatal("baseline version order incorrect")
	}
	if got := newer(f.tags, "latest", cfg.Repositories[0]); len(got) != 0 {
		t.Fatal("guessed ordering for latest")
	}
}

func TestRegistryLink(t *testing.T) {
	for _, tt := range []struct{ image, url, label string }{
		{"alpine", "https://hub.docker.com/_/alpine", "Docker Hub"},
		{"linuxserver/nextcloud", "https://hub.docker.com/r/linuxserver/nextcloud", "Docker Hub"},
		{"janzi/tagwatch", "https://hub.docker.com/r/janzi/tagwatch", "Docker Hub"},
		{"quay.io/prometheus/node-exporter", "https://quay.io/repository/prometheus/node-exporter", "Quay"},
		{"registry.gitlab.com/group/project/app", "https://gitlab.com/group/project", "GitLab"},
		{"ghcr.io/janzi/tagwatch", "", ""},
		{"mcr.microsoft.com/dotnet/runtime", "", ""},
		{"gcr.io/distroless/static-debian12", "", ""},
	} {
		repo, err := config.ParseRepository(tt.image)
		if err != nil {
			t.Fatal(err)
		}
		url, label := registryLink(repo)
		if url != tt.url || label != tt.label {
			t.Errorf("%s: got %q %q; want %q %q", tt.image, url, label, tt.url, tt.label)
		}
	}
	// The report must carry the link for rendering.
	cfg := testConfig(t)
	m, err := New(cfg, &fakeRegistry{tags: map[string]string{}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	row := getReport(m).Repositories[0]
	if row.RegistryURL != "https://hub.docker.com/_/alpine" || row.RegistryLabel != "Docker Hub" {
		t.Fatalf("%q %q", row.RegistryURL, row.RegistryLabel)
	}
}

func TestUpdateSummary(t *testing.T) {
	cfg := testConfig(t)
	cfg.Repositories[0].Baseline = "v1.9.0"
	f := &fakeRegistry{tags: map[string]string{"v1.9.0": "a", "1.10.0": "b", "2.0.0": "c", "2.0.0-rc.1": "d"}}
	m, err := New(cfg, f, nil)
	if err != nil {
		t.Fatal(err)
	}
	m.Poll(context.Background())
	report := getReport(m)
	if len(report.Summaries) != 1 {
		t.Fatalf("%+v", report.Summaries)
	}
	s := report.Summaries[0]
	if s.Image != "alpine" || s.Latest != "2.0.0" || s.Count != 2 {
		t.Fatalf("%+v", s)
	}
	if s.Anchor != "repo-index-docker-io-library-alpine" || report.Repositories[0].Anchor != s.Anchor {
		t.Fatalf("summary anchor %q does not match section anchor %q", s.Anchor, report.Repositories[0].Anchor)
	}
}

func TestUpdateSummaryFromRunningUpdates(t *testing.T) {
	cfg := testConfig(t) // No baseline: only the running container can produce updates.
	p := v1.Platform{OS: "linux", Architecture: "amd64"}
	f := &fakeRegistry{tags: map[string]string{"1.9.0": "x", "1.10.0": "y", "2.0.0": "z"}, configDigest: "sha256:old"}
	rt := fakeRuntime{containers: []docker.Container{
		{Name: "app", Image: "alpine:1.9.0", Repo: "index.docker.io/library/alpine", Tag: "1.9.0", ImageID: "sha256:old", Platform: p},
	}}
	m, err := New(cfg, f, rt)
	if err != nil {
		t.Fatal(err)
	}
	m.Poll(context.Background())
	report := getReport(m)
	if len(report.Summaries) != 1 || report.Summaries[0].Latest != "2.0.0" || report.Summaries[0].Count != 2 {
		t.Fatalf("%+v", report.Summaries)
	}
}

func TestUpdateSummaryOmitsImagesWithoutUpdates(t *testing.T) {
	cfg := testConfig(t)
	cfg.Repositories[0].Baseline = "2.0.0"
	f := &fakeRegistry{tags: map[string]string{"1.9.0": "a", "2.0.0": "b"}}
	m, err := New(cfg, f, nil)
	if err != nil {
		t.Fatal(err)
	}
	m.Poll(context.Background())
	if report := getReport(m); len(report.Summaries) != 0 {
		t.Fatalf("%+v", report.Summaries)
	}
}

func TestViewDuringPolling(t *testing.T) {
	cfg := testConfig(t)
	m, err := New(cfg, &fakeRegistry{tags: map[string]string{"1.0.0": "a"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			_ = getReport(m)
		}
	}()
	for i := 0; i < 5; i++ {
		m.Poll(context.Background())
	}
	wg.Wait()
}

func TestCanceledSnapshotDoesNotInitialize(t *testing.T) {
	cfg := testConfig(t)
	m, err := New(cfg, &fakeRegistry{tags: map[string]string{"1.0.0": "a"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m.Poll(ctx)
	if getReport(m).Repositories[0].Initialized {
		t.Fatal("canceled poll initialized baseline")
	}
}

func TestScopePendingSkipsTagsAlreadyDeployed(t *testing.T) {
	cfg := testConfig(t)
	f := &fakeRegistry{tags: map[string]string{"v1.0.0": "a", "v1.1.0": "b", "v1.2.0": "c"}, configDigest: "sha256:current"}
	rt := fakeRuntime{containers: []docker.Container{
		{Name: "app", Image: "alpine:v1.2.0", Repo: "index.docker.io/library/alpine", Tag: "v1.2.0", ImageID: "sha256:current", Platform: v1.Platform{OS: "linux", Architecture: "amd64"}},
	}}
	m, err := New(cfg, f, rt)
	if err != nil {
		t.Fatal(err)
	}
	m.Poll(context.Background())
	if got := f.requested(); len(got) != 3 {
		t.Fatalf("full scan requested %v, want all three tags", got)
	}

	cfg.Repositories[0].Scope = "pending"
	f.resetRequests()
	m, err = New(cfg, f, rt)
	if err != nil {
		t.Fatal(err)
	}
	m.Poll(context.Background())
	if got := f.requested(); len(got) != 1 || got[0] != "v1.2.0" {
		t.Fatalf("pending scan requested %v, want only the running tag", got)
	}
	row := getReport(m).Repositories[0]
	if row.TagCount != 3 {
		t.Fatalf("pruned scan reported %d tags, want the full baseline of 3", row.TagCount)
	}
	if len(row.History) != 0 {
		t.Fatalf("deployed tags still reported: %v", row.History)
	}

	// A tag published after the baseline must still be found.
	f.tags["v1.3.0"] = "d"
	f.resetRequests()
	m.Poll(context.Background())
	got := f.requested()
	if len(got) != 2 || !contains(got, "v1.2.0") || !contains(got, "v1.3.0") {
		t.Fatalf("pending scan requested %v, want the running tag and the new tag", got)
	}
	row = getReport(m).Repositories[0]
	if len(row.History) != 1 || row.History[0].Tag != "v1.3.0" || row.History[0].Kind != "new tag" {
		t.Fatalf("new tag not observed: %v", row.History)
	}
}

func contains(tags []string, want string) bool {
	for _, tag := range tags {
		if tag == want {
			return true
		}
	}
	return false
}

func TestTransientDigestFailureIsRetried(t *testing.T) {
	cfg := testConfig(t)
	f := &fakeRegistry{tags: map[string]string{"1.0.0": "a", "1.1.0": "b"}, fail: "1.1.0", flaky: map[string]int{"1.1.0": 2}}
	m, err := New(cfg, f, nil)
	if err != nil {
		t.Fatal(err)
	}
	m.Poll(context.Background())
	row := getReport(m).Repositories[0]
	if row.Error != "" {
		t.Fatalf("transient failure was reported: %s", row.Error)
	}
	if !row.Initialized || row.TagCount != 2 {
		t.Fatalf("baseline incomplete after retry: %+v", row)
	}
	if got := f.requested(); len(got) != 4 {
		t.Fatalf("requests %v, want 1.1.0 retried twice", got)
	}
}

func TestDockerIsInspectedOncePerPoll(t *testing.T) {
	cfg := testConfig(t)
	cfg.Repositories = []config.Repository{{Image: "alpine"}, {Image: "nginx"}}
	calls := 0
	f := &fakeRegistry{tags: map[string]string{"1.0.0": "a"}}
	m, err := New(cfg, f, fakeRuntime{containers: []docker.Container{
		{Name: "app", Image: "alpine:1.0.0", Repo: "index.docker.io/library/alpine", Tag: "1.0.0", ImageID: "sha256:current", Platform: v1.Platform{OS: "linux", Architecture: "amd64"}},
	}, calls: &calls})
	if err != nil {
		t.Fatal(err)
	}
	m.Poll(context.Background())
	if calls != 1 {
		t.Fatalf("Docker inspected %d times per poll, want 1", calls)
	}
}

func TestThrottledDigestIsNotRetried(t *testing.T) {
	cfg := testConfig(t)
	cfg.ScanConcurrency = 1
	f := &fakeRegistry{tags: map[string]string{"1.0.0": "a"}, throttle: "1.0.0"}
	m, err := New(cfg, f, nil)
	if err != nil {
		t.Fatal(err)
	}
	m.Poll(context.Background())
	if got := f.requested(); len(got) != 1 {
		t.Fatalf("requests %v, want a single attempt while throttled", got)
	}
	if row := getReport(m).Repositories[0]; !strings.Contains(row.Error, "throttled") {
		t.Fatalf("throttling not reported: %+v", row)
	}
}

func TestFailedScanResumesFromPartialResults(t *testing.T) {
	cfg := testConfig(t)
	cfg.ScanConcurrency = 1
	f := &fakeRegistry{tags: map[string]string{"1.0.0": "a", "1.1.0": "b", "1.2.0": "c"}, fail: "1.2.0"}
	m, err := New(cfg, f, nil)
	if err != nil {
		t.Fatal(err)
	}
	m.Poll(context.Background())
	if getReport(m).Repositories[0].Initialized {
		t.Fatal("failed scan initialized baseline")
	}
	resolved := map[string]bool{}
	for _, tag := range f.requested() {
		resolved[tag] = tag != "1.2.0"
	}

	f.fail = ""
	f.resetRequests()
	m.Poll(context.Background())
	got := f.requested()
	for _, tag := range got {
		if resolved[tag] {
			t.Fatalf("requests %v repeat %s, which the failed scan resolved", got, tag)
		}
	}
	if !contains(got, "1.2.0") {
		t.Fatalf("requests %v, want the failed tag again", got)
	}
	rs := m.state.Repositories["index.docker.io/library/alpine"]
	if !rs.Initialized || len(rs.Tags) != 3 || rs.Partial != nil {
		t.Fatalf("resumed scan incomplete: %+v", rs)
	}

	// Partial results older than partialMaxAge are discarded.
	f.fail = "1.2.0"
	m.Poll(context.Background())
	m.state.Repositories["index.docker.io/library/alpine"].PartialSince = time.Now().Add(-partialMaxAge - time.Hour)
	f.fail = ""
	f.resetRequests()
	m.Poll(context.Background())
	if got := f.requested(); len(got) != 3 {
		t.Fatalf("requests %v, want a full scan after partial results expired", got)
	}
}

func TestStableTagsAreCheckedInRotatingBatches(t *testing.T) {
	cfg := testConfig(t)
	cfg.Repositories[0].StableAfterDays = 7
	cfg.Repositories[0].StableBatches = 3
	f := &fakeRegistry{tags: map[string]string{}}
	for i := 0; i < 12; i++ {
		f.tags[fmt.Sprintf("1.%d.0", i)] = "a"
	}
	m, err := New(cfg, f, nil)
	if err != nil {
		t.Fatal(err)
	}
	m.Poll(context.Background())
	rs := m.state.Repositories["index.docker.io/library/alpine"]
	for tag := range rs.Seen {
		rs.Seen[tag] = time.Now().Add(-8 * 24 * time.Hour)
	}

	// Over one full rotation every stable tag is checked exactly once.
	f.tags["2.0.0"] = "b"
	counts := map[string]int{}
	for i := 0; i < 3; i++ {
		f.resetRequests()
		m.Poll(context.Background())
		for _, tag := range f.requested() {
			counts[tag]++
		}
	}
	for i := 0; i < 12; i++ {
		if tag := fmt.Sprintf("1.%d.0", i); counts[tag] != 1 {
			t.Fatalf("stable tag %s checked %d times in one rotation: %v", tag, counts[tag], counts)
		}
	}
	if counts["2.0.0"] != 3 {
		t.Fatalf("recent tag checked %d times, want every poll", counts["2.0.0"])
	}
	row := getReport(m).Repositories[0]
	if row.TagCount != 13 || len(row.History) != 1 || row.History[0].Tag != "2.0.0" {
		t.Fatalf("rotation changed the snapshot: %+v", row)
	}
}

func TestRunningComparisonsAvoidRegistryRequests(t *testing.T) {
	cfg := testConfig(t)
	p := v1.Platform{OS: "linux", Architecture: "amd64"}
	f := &fakeRegistry{tags: map[string]string{"1.0.0": "sha256:index"}, configDigest: "sha256:image"}
	pulled := docker.Container{Name: "pulled", Repo: "index.docker.io/library/alpine", Tag: "1.0.0", ImageID: "sha256:image", Platform: p,
		RepoDigests: []string{"index.docker.io/library/alpine@sha256:index"}}
	rebuilt := docker.Container{Name: "a", Repo: "index.docker.io/library/alpine", Tag: "1.0.0", ImageID: "sha256:image", Platform: p}
	twin := rebuilt
	twin.Name = "b"

	// Pulled by the digest the tag points to: no registry request.
	m, err := New(cfg, f, fakeRuntime{containers: []docker.Container{pulled}})
	if err != nil {
		t.Fatal(err)
	}
	m.Poll(context.Background())
	if f.configCalls != 0 || !getReport(m).Repositories[0].Running[0].ContentMatches {
		t.Fatalf("calls=%d running=%+v, want a match without registry request", f.configCalls, getReport(m).Repositories[0].Running)
	}

	// Two containers on one tag/platform share a single lookup, which is then cached,
	// also across restarts.
	m, err = New(cfg, f, fakeRuntime{containers: []docker.Container{rebuilt, twin}})
	if err != nil {
		t.Fatal(err)
	}
	m.Poll(context.Background())
	if f.configCalls != 1 {
		t.Fatalf("calls=%d, want one lookup for two containers", f.configCalls)
	}
	m, err = New(cfg, f, fakeRuntime{containers: []docker.Container{rebuilt, twin}})
	if err != nil {
		t.Fatal(err)
	}
	m.Poll(context.Background())
	if f.configCalls != 1 || !getReport(m).Repositories[0].Running[0].ContentMatches {
		t.Fatalf("calls=%d, want the persisted cache to answer", f.configCalls)
	}

	// A moved tag misses the cache.
	f.tags["1.0.0"] = "sha256:index2"
	f.configDigest = "sha256:image2"
	m.Poll(context.Background())
	if f.configCalls != 2 || !strings.Contains(getReport(m).Repositories[0].Running[0].Status, "different image content") {
		t.Fatalf("calls=%d running=%+v, want a fresh lookup after the tag moved", f.configCalls, getReport(m).Repositories[0].Running)
	}
}
