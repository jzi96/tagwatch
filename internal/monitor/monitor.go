package monitor

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"

	"tagwatch/internal/config"
	"tagwatch/internal/docker"
)

type Registry interface {
	Tags(context.Context, name.Repository) ([]string, error)
	Digest(context.Context, name.Repository, string) (string, error)
	ConfigDigest(context.Context, name.Repository, string, v1.Platform) (string, error)
}

type Runtime interface {
	Running(context.Context) ([]docker.Container, error)
}

type RunningReport struct {
	Name           string
	Image          string
	Tag            string
	Status         string
	Updates        []string
	ContentMatches bool
}

type RepositoryReport struct {
	Image         string
	Canonical     string
	Anchor        string
	RegistryURL   string
	RegistryLabel string
	LastSuccess   time.Time
	LastAttempt   time.Time
	Initialized   bool
	TagCount      int
	Error         string
	History       []Event
	Running       []RunningReport
	Baseline      string
	Updates       []string
}

// RepoSummary is one row of the page-top summary: an image with newer versions
// available and the newest of them.
type RepoSummary struct {
	Image  string
	Anchor string
	Latest string
	Count  int
}

type Report struct {
	Generated    time.Time
	HistoryDays  int
	Interval     string
	DockerStatus string
	StateError   string
	Summaries    []RepoSummary
	Repositories []RepositoryReport
}

type Monitor struct {
	cfg      config.Config
	registry Registry
	runtime  Runtime
	state    State // Owned by the polling goroutine only.
	mu       sync.RWMutex
	report   Report // Immutable after publication.
}

func New(cfg config.Config, registry Registry, runtime Runtime) (*Monitor, error) {
	s, err := LoadState(cfg.StateFile)
	if err != nil {
		return nil, err
	}
	m := &Monitor{cfg: cfg, registry: registry, runtime: runtime, state: s}
	m.report = m.makeReport(s, time.Now().UTC())
	summarizeUpdates(&m.report)
	if runtime != nil {
		m.report.DockerStatus = "Docker inspection pending."
	}
	return m, nil
}

// View holds the read lock during rendering; no network or disk access occurs here.
func (m *Monitor) View(fn func(Report)) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	fn(m.report)
}

func (m *Monitor) publish(r Report) { m.mu.Lock(); m.report = r; m.mu.Unlock() }

func (m *Monitor) Run(ctx context.Context) {
	interval, _ := time.ParseDuration(m.cfg.Interval)
	for {
		if ctx.Err() != nil {
			return
		}
		m.Poll(ctx)
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (m *Monitor) Poll(ctx context.Context) {
	// Build a detached candidate; a failed disk write must not advance the baseline.
	next := State{Version: 1, Repositories: map[string]*RepositoryState{}}
	timeout, _ := time.ParseDuration(m.cfg.Timeout)
	retention := time.Duration(m.cfg.HistoryDays) * 24 * time.Hour
	// A registry session (ping and tokens) is shared by all requests of one poll.
	if r, ok := m.registry.(interface{ Reset() }); ok {
		r.Reset()
	}

	// One Docker inspection per poll. Its tags also decide which manifests are worth fetching.
	var containers []docker.Container
	var dockerErr error
	if m.runtime != nil {
		op, cancel := context.WithTimeout(ctx, timeout)
		containers, dockerErr = m.runtime.Running(op)
		cancel()
		if dockerErr != nil {
			slog.Warn("docker inspection failed", "error", dockerErr)
		}
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, m.pollConcurrency())
	for _, r := range m.cfg.Repositories {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(r config.Repository) {
			defer wg.Done()
			defer func() { <-sem }()
			repo, _ := config.ParseRepository(r.Image)
			rs := RepositoryState{}
			if old := m.state.Repositories[repo.Name()]; old != nil {
				rs = *old
			}
			tags := containerTags(containers, repo.Name())
			op, cancel := context.WithTimeout(ctx, timeout)
			result, partial, err := m.snapshot(op, repo, r, rs, tags)
			cancel()
			now := time.Now().UTC()
			if err != nil {
				rs.LastAttempt, rs.Error = now, err.Error()
				rs.KeepPartial(partial, now)
				slog.Warn("repository check failed", "repository", r.Image, "error", err)
			} else {
				rs.Apply(result, now, retention)
				slog.Info("repository checked", "repository", r.Image, "tags", len(result))
			}
			mu.Lock()
			next.Repositories[repo.Name()] = &rs
			mu.Unlock()
		}(r)
	}
	wg.Wait()
	if ctx.Err() != nil {
		return
	}
	// Container comparisons run before the write so their config digest cache persists.
	report := m.makeReport(next, time.Now().UTC())
	if m.runtime != nil {
		op, cancel := context.WithTimeout(ctx, timeout)
		m.addRunning(op, &report, next, containers, dockerErr)
		cancel()
	}
	summarizeUpdates(&report)
	if err := SaveState(m.cfg.StateFile, next); err != nil {
		r := m.makeReport(m.state, time.Now().UTC())
		summarizeUpdates(&r)
		r.StateError = fmt.Sprintf("Cannot persist results; baseline was not advanced: %v", err)
		m.publish(r)
		slog.Error("state write failed", "error", err)
		return
	}
	m.state = next
	m.publish(report)
}

// pollConcurrency bounds how many repositories are checked at once. Config values are
// clamped here so a Config built without config.Load still makes progress.
func (m *Monitor) pollConcurrency() int {
	n := m.cfg.PollConcurrency
	if n < 1 {
		n = 3
	}
	if n > len(m.cfg.Repositories) {
		n = len(m.cfg.Repositories)
	}
	if n < 1 {
		n = 1
	}
	return n
}

func (m *Monitor) scanConcurrency() int {
	n := m.cfg.ScanConcurrency
	if n < 1 {
		return 4
	}
	if n > 64 {
		return 64
	}
	return n
}

// containerTags returns the tags of the containers belonging to one repository.
func containerTags(containers []docker.Container, repo string) []string {
	var tags []string
	for _, ctr := range containers {
		if ctr.Repo == repo && ctr.Tag != "" {
			tags = append(tags, ctr.Tag)
		}
	}
	return tags
}

// snapshot resolves the digest of every accepted tag. On failure it returns the
// digests resolved so far (including resumed ones) for the next attempt.
func (m *Monitor) snapshot(ctx context.Context, repo name.Repository, cfg config.Repository, prev RepositoryState, containerTags []string) (map[string]string, map[string]string, error) {
	tags, err := m.registry.Tags(ctx, repo)
	if err != nil {
		return nil, nil, err
	}
	var selected []string
	seen := map[string]bool{}
	for _, tag := range tags {
		if cfg.Accept(tag) && !seen[tag] {
			if _, err := name.NewTag(repo.Name()+":"+tag, name.StrictValidation); err != nil {
				return nil, nil, err
			}
			seen[tag] = true
			selected = append(selected, tag)
		}
	}
	// Resume a failed scan: digests it already resolved are not requested again.
	now := time.Now().UTC()
	resumed := map[string]string{}
	pending := make([]string, 0, len(selected))
	carry := prev.resumable(now)
	for _, tag := range selected {
		if digest, ok := carry[tag]; ok && digest != "" {
			resumed[tag] = digest
			continue
		}
		pending = append(pending, tag)
	}
	// Bound registry traffic. All accepted tags are checked by default, so moved version
	// tags are detected too. A partial failure never replaces a complete baseline.
	scan, skip := m.scanTargets(pending, prev, containerTags, cfg.Scope)
	scan, skip = stableTargets(scan, skip, prev, containerTags, cfg, now)
	type result struct {
		tag, digest string
		err         error
	}
	jobs := make(chan string)
	results := make(chan result)
	op, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	for i := 0; i < m.scanConcurrency(); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for tag := range jobs {
				// After the first failure no new request is started.
				if op.Err() != nil {
					return
				}
				digest, err := m.digest(op, repo, tag)
				// The collector drains results until close, so this send cannot block forever.
				results <- result{tag, digest, err}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for _, tag := range scan {
			select {
			case jobs <- tag:
			case <-op.Done():
				return
			}
		}
	}()
	go func() { wg.Wait(); close(results) }()
	// fetched collects only digests resolved from the registry (now or by a resumed
	// scan); digests carried from the baseline are not partial progress.
	fetched := make(map[string]string, len(scan)+len(resumed))
	for tag, digest := range resumed {
		fetched[tag] = digest
	}
	var snapshotErr error
	for got := range results {
		if got.err != nil {
			if snapshotErr == nil {
				snapshotErr = got.err
				cancel()
			}
			continue
		}
		fetched[got.tag] = got.digest
	}
	if snapshotErr == nil {
		snapshotErr = ctx.Err()
	}
	if snapshotErr != nil {
		return nil, fetched, snapshotErr
	}
	snapshot := make(map[string]string, len(selected))
	for tag, digest := range skip {
		snapshot[tag] = digest
	}
	for tag, digest := range fetched {
		snapshot[tag] = digest
	}
	return snapshot, nil, nil
}

// scanTargets splits accepted tags into tags that need a manifest request and tags whose
// known digest is carried forward. scope=pending skips only tags that are already known and
// cannot produce a pending change: an observed tag at or below the oldest running version is
// hidden by pendingChanges anyway. Unknown tags are always fetched, so a baseline stays
// complete and a newly published tag is never missed. Tags equal to a running tag stay
// scanned because their content still has to be compared.
func (m *Monitor) scanTargets(selected []string, prev RepositoryState, running []string, scope string) ([]string, map[string]string) {
	scan := selected
	if scope != "pending" || !prev.Initialized || len(running) == 0 {
		return scan, nil
	}
	oldest := (*semver.Version)(nil)
	live := map[string]bool{}
	for _, tag := range running {
		live[tag] = true
		if v := config.Version(tag); v != nil && (oldest == nil || v.LessThan(oldest)) {
			oldest = v
		}
	}
	if oldest == nil {
		return scan, nil
	}
	skip := map[string]string{}
	kept := make([]string, 0, len(selected))
	for _, tag := range selected {
		if live[tag] {
			kept = append(kept, tag)
			continue
		}
		v := config.Version(tag)
		if v == nil || v.GreaterThan(oldest) {
			kept = append(kept, tag)
			continue
		}
		if digest, ok := prev.Tags[tag]; ok && digest != "" {
			skip[tag] = digest
			continue
		}
		kept = append(kept, tag)
	}
	return kept, skip
}

// stableTargets carries forward the known digest of full SemVer tags that were first
// observed at least StableAfterDays ago, except for one rotating batch per poll. Unknown,
// recent, non-SemVer, and running tags are always requested.
func stableTargets(scan []string, skip map[string]string, prev RepositoryState, running []string, cfg config.Repository, now time.Time) ([]string, map[string]string) {
	if cfg.StableAfterDays <= 0 || !prev.Initialized {
		return scan, skip
	}
	batches := cfg.StableBatches
	if batches < 1 {
		batches = 10
	}
	slot := uint32(prev.Rotation % batches)
	stableAfter := time.Duration(cfg.StableAfterDays) * 24 * time.Hour
	live := map[string]bool{}
	for _, tag := range running {
		live[tag] = true
	}
	kept := make([]string, 0, len(scan))
	for _, tag := range scan {
		digest, known := prev.Tags[tag]
		first, seen := prev.Seen[tag]
		if live[tag] || config.Version(tag) == nil || !known || digest == "" || !seen || now.Sub(first) < stableAfter || batch(tag, batches) == slot {
			kept = append(kept, tag)
			continue
		}
		if skip == nil {
			skip = map[string]string{}
		}
		skip[tag] = digest
	}
	return kept, skip
}

// batch assigns a tag to a stable rotation group, independent of listing order.
func batch(tag string, batches int) uint32 {
	h := fnv.New32a()
	h.Write([]byte(tag))
	return h.Sum32() % uint32(batches)
}

// digest retries transient registry failures. A tag that keeps failing still aborts the
// repository scan, so a partial scan never replaces the baseline. Throttling is never
// retried here: more requests would only extend the rate limit.
func (m *Monitor) digest(ctx context.Context, repo name.Repository, tag string) (string, error) {
	backoff := []time.Duration{250 * time.Millisecond, time.Second}
	for attempt := 0; ; attempt++ {
		digest, err := m.registry.Digest(ctx, repo, tag)
		if err == nil && digest != "" {
			return digest, nil
		}
		if err == nil {
			err = fmt.Errorf("empty manifest digest for %s", tag)
		}
		if attempt >= len(backoff) || throttled(err) {
			return "", err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(backoff[attempt]):
		}
	}
}

// throttled matches registry.ThrottledError without importing the registry package.
func throttled(err error) bool {
	var t interface{ RetryAt() time.Time }
	return errors.As(err, &t)
}

func (m *Monitor) makeReport(s State, now time.Time) Report {
	r := Report{Generated: now, HistoryDays: m.cfg.HistoryDays, Interval: m.cfg.Interval, DockerStatus: "Docker inspection disabled."}
	for _, cfg := range m.cfg.Repositories {
		repo, _ := config.ParseRepository(cfg.Image)
		row := RepositoryReport{Image: cfg.Image, Canonical: repo.Name(), Anchor: anchor(repo.Name()), Baseline: cfg.Baseline}
		row.RegistryURL, row.RegistryLabel = registryLink(repo)
		if rs := s.Repositories[repo.Name()]; rs != nil {
			row.LastSuccess, row.LastAttempt = rs.LastSuccess, rs.LastAttempt
			row.Initialized, row.Error, row.TagCount = rs.Initialized, rs.Error, len(rs.Tags)
			cutoff := now.Add(-time.Duration(m.cfg.HistoryDays) * 24 * time.Hour)
			visible := make([]Event, 0, len(rs.History))
			for _, e := range rs.History {
				if !e.Detected.Before(cutoff) && cfg.Accept(e.Tag) {
					visible = append(visible, e)
				}
			}
			row.History = newestPerTag(visible)
			sort.Slice(row.History, func(i, j int) bool {
				a, b := row.History[i], row.History[j]
				if a.Detected.Equal(b.Detected) {
					return config.CompareTags(a.Tag, b.Tag) > 0
				}
				return a.Detected.After(b.Detected)
			})
			if cfg.Baseline != "" {
				row.Updates = newer(rs.Tags, cfg.Baseline, cfg)
			}
		}
		r.Repositories = append(r.Repositories, row)
	}
	return r
}

// newestPerTag collapses repeated changes of the same tag into the most recently
// observed event. The persisted history keeps every change; only the report shows
// one row per tag, so an upstream rebuild of a mutable tag is not listed once per poll.
func newestPerTag(events []Event) []Event {
	kept := make(map[string]Event, len(events))
	for _, e := range events {
		prev, ok := kept[e.Tag]
		if !ok || !e.Detected.Before(prev.Detected) {
			kept[e.Tag] = e
		}
	}
	result := make([]Event, 0, len(kept))
	for _, e := range kept {
		result = append(result, e)
	}
	return result
}

// pendingChanges drops events that every running container of a repository already
// provides, so an applied update disappears from the report. A container still
// lagging behind keeps the event visible. A container on the exact tag counts as
// deployed only while its platform image content still matches the registry, and
// non-SemVer tags cannot be ordered, so anything else stays pending.
func pendingChanges(events []Event, running []RunningReport) []Event {
	if len(events) == 0 || len(running) == 0 {
		return events
	}
	pending := make([]Event, 0, len(events))
	for _, e := range events {
		if !deployed(running, e.Tag) {
			pending = append(pending, e)
		}
	}
	return pending
}

func deployed(running []RunningReport, tag string) bool {
	want := config.Version(tag)
	for _, ctr := range running {
		if ctr.Tag == tag {
			if !ctr.ContentMatches {
				return false
			}
			continue
		}
		if have := config.Version(ctr.Tag); want != nil && have != nil && !have.LessThan(want) {
			continue
		}
		return false
	}
	return true
}

func newer(tags map[string]string, baseline string, cfg config.Repository) []string {
	base := config.Version(baseline)
	if base == nil {
		return nil
	}
	var result []string
	for tag := range tags {
		if v := config.Version(tag); v != nil && v.GreaterThan(base) && cfg.Accept(tag) {
			result = append(result, tag)
		}
	}
	sort.Slice(result, func(i, j int) bool { return config.CompareTags(result[i], result[j]) > 0 })
	return result
}

// registryLink maps a repository to its registry web UI so readers can open the
// image details. It returns an empty URL for registries without a known public
// browse page (ghcr.io, gcr.io, mcr.microsoft.com, ...), so no link is rendered.
func registryLink(repo name.Repository) (url, label string) {
	host, path := repo.Registry.Name(), repo.RepositoryStr()
	switch host {
	case "index.docker.io", "docker.io", "registry-1.docker.io", "registry.hub.docker.com":
		// Official images resolve to library/<name> and live under hub.docker.com/_/<name>.
		if name, ok := strings.CutPrefix(path, "library/"); ok && !strings.Contains(name, "/") {
			return "https://hub.docker.com/_/" + name, "Docker Hub"
		}
		return "https://hub.docker.com/r/" + path, "Docker Hub"
	case "quay.io":
		return "https://quay.io/repository/" + path, "Quay"
	case "registry.gitlab.com", "gitlab.com":
		// The registry UI is the project page; the last path element is the image.
		if i := strings.LastIndex(path, "/"); i > 0 {
			return "https://gitlab.com/" + path[:i], "GitLab"
		}
	}
	return "", ""
}

// anchor builds a page anchor for a repository section from its canonical name.
func anchor(canonical string) string {
	var b strings.Builder
	b.WriteString("repo-")
	dash := false
	for _, r := range strings.ToLower(canonical) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		default:
			if !dash && b.Len() > len("repo-") {
				b.WriteByte('-')
				dash = true
			}
		}
	}
	return b.String()
}

// summarizeUpdates fills Report.Summaries with the newest available version per
// repository that has updates, combining configured-baseline updates with the
// updates found for running containers.
func summarizeUpdates(report *Report) {
	for i := range report.Repositories {
		row := &report.Repositories[i]
		seen := map[string]bool{}
		var candidates []string
		add := func(tags []string) {
			for _, tag := range tags {
				if !seen[tag] {
					seen[tag] = true
					candidates = append(candidates, tag)
				}
			}
		}
		add(row.Updates)
		for _, ctr := range row.Running {
			add(ctr.Updates)
		}
		if len(candidates) == 0 {
			continue
		}
		latest := candidates[0]
		for _, tag := range candidates[1:] {
			if config.CompareTags(tag, latest) > 0 {
				latest = tag
			}
		}
		report.Summaries = append(report.Summaries, RepoSummary{Image: row.Image, Anchor: row.Anchor, Latest: latest, Count: len(candidates)})
	}
}

// configLookup is one per-poll ConfigDigest result, shared by containers on the same
// repository, tag, and platform.
type configLookup struct {
	digest string
	err    error
}

// runningConfig returns the registry config digest for a container's tag and platform
// with as few registry requests as possible. tagDigest is the tag's manifest/index
// digest verified by this poll ("" if unknown or stale). cache maps
// "manifest-digest platform" to config digest: that pair never changes.
func (m *Monitor) runningConfig(ctx context.Context, repo name.Repository, ctr docker.Container, tagDigest string, cache, used map[string]string, lookups map[string]configLookup) (string, error) {
	key := tagDigest + " " + ctr.Platform.String()
	if tagDigest != "" {
		// The local image was pulled by exactly the digest the tag points to now.
		for _, d := range ctr.RepoDigests {
			if d == repo.Name()+"@"+tagDigest {
				return ctr.ImageID, nil
			}
		}
		if digest, ok := cache[key]; ok {
			used[key] = digest
			return digest, nil
		}
	}
	lookupKey := repo.Name() + ":" + ctr.Tag + " " + ctr.Platform.String()
	got, ok := lookups[lookupKey]
	if !ok {
		got.digest, got.err = m.registry.ConfigDigest(ctx, repo, ctr.Tag, ctr.Platform)
		lookups[lookupKey] = got
	}
	if got.err == nil && tagDigest != "" {
		used[key] = got.digest
	}
	return got.digest, got.err
}

func (m *Monitor) addRunning(ctx context.Context, report *Report, s State, containers []docker.Container, err error) {
	if err != nil {
		report.DockerStatus = "Docker inspection failed; running comparisons unavailable: " + err.Error()
		return
	}
	report.DockerStatus = "Docker inspection enabled. Only configured repositories are shown."
	lookups := map[string]configLookup{}
	for i := range report.Repositories {
		row := &report.Repositories[i]
		rs := s.Repositories[row.Canonical]
		cfg := m.cfg.Repositories[i]
		repo, _ := config.ParseRepository(cfg.Image)
		used := map[string]string{}
		for _, ctr := range containers {
			if ctr.Repo != row.Canonical {
				continue
			}
			running := RunningReport{Name: ctr.Name, Image: ctr.Image, Tag: ctr.Tag}
			if rs != nil {
				running.Updates = newer(rs.Tags, ctr.Tag, cfg)
			}
			switch {
			case ctr.Tag == "":
				running.Status = "Digest-pinned image: version ordering unavailable."
			case ctr.ImageID == "" || ctr.Platform.OS == "" || ctr.Platform.Architecture == "":
				running.Status = "Local image identity/platform unavailable; digest comparison skipped."
			default:
				// Tag digests are trusted only after this poll's check of the repository succeeded.
				tagDigest, cache := "", map[string]string(nil)
				if rs != nil && rs.Error == "" {
					tagDigest, cache = rs.Tags[ctr.Tag], rs.ConfigDigests
				}
				digest, err := m.runningConfig(ctx, repo, ctr, tagDigest, cache, used, lookups)
				switch {
				case err != nil:
					running.Status = "Cannot compare running image: " + err.Error()
				case digest != ctr.ImageID:
					running.Status = "Same tag now points to different image content for this platform."
				default:
					running.Status = "Same tag matches running image content for this platform."
					running.ContentMatches = true
				}
				if config.Version(ctr.Tag) == nil {
					running.Status += " Non-SemVer tag: version ordering unavailable."
				}
			}
			row.Running = append(row.Running, running)
		}
		// Only entries used this poll are kept, which bounds the cache to running images.
		if rs != nil {
			rs.ConfigDigests = used
		}
		sort.Slice(row.Running, func(i, j int) bool { return row.Running[i].Name < row.Running[j].Name })
		row.History = pendingChanges(row.History, row.Running)
	}
}
