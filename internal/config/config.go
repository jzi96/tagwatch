package config

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/google/go-containerregistry/pkg/name"
	"gopkg.in/yaml.v3"
)

type Config struct {
	Listen       string `yaml:"listen"`
	Interval     string `yaml:"interval"`
	Timeout      string `yaml:"timeout"`
	StateFile    string `yaml:"state_file"`
	HistoryDays  int    `yaml:"history_days"`
	DockerSocket string `yaml:"docker_socket"`
	// ScanConcurrency is the number of manifest requests per repository;
	// PollConcurrency is the number of repositories checked at the same time.
	// Total requests in flight are the product of both.
	ScanConcurrency int `yaml:"scan_concurrency"`
	PollConcurrency int `yaml:"poll_concurrency"`
	// RegistryRate (requests per second, 0 = unlimited) and RegistryConcurrency limit
	// requests per registry host across all repositories on that host.
	RegistryRate        float64 `yaml:"registry_rate"`
	RegistryConcurrency int     `yaml:"registry_concurrency"`
	// RegistryAuth is "anonymous" (default) or "keychain": Docker config.json and
	// credential helpers, located through DOCKER_CONFIG or ~/.docker.
	RegistryAuth string       `yaml:"registry_auth"`
	Repositories []Repository `yaml:"repositories"`
}

type Repository struct {
	Image              string   `yaml:"image"`
	Baseline           string   `yaml:"baseline"`
	SemverOnly         *bool    `yaml:"semver_only"`
	IncludePrereleases bool     `yaml:"include_prereleases"`
	Allow              []string `yaml:"allow"`
	Deny               []string `yaml:"deny"`
	compiledAllow      []compiledFilter
	compiledDeny       []compiledFilter
	// Scope selects which tags get manifest requests after the baseline exists:
	// "all" (default) checks every accepted tag, "pending" checks only tags that
	// could still appear as a pending change.
	Scope string `yaml:"scope"`
	// StableAfterDays (0 = off) treats full SemVer tags first observed at least this
	// many days ago as unlikely to change: each poll checks only one of StableBatches
	// rotating groups of them, so every such tag is still checked every StableBatches polls.
	StableAfterDays int `yaml:"stable_after_days"`
	StableBatches   int `yaml:"stable_batches"`
}

type compiledFilter struct {
	pattern string
	regex   *regexp.Regexp
}

func Load(path string) (Config, error) {
	c := Config{Listen: ":8080", Interval: "1h", Timeout: "5m", StateFile: "/data/state.json", HistoryDays: 30, ScanConcurrency: 4, PollConcurrency: 3, RegistryRate: 10, RegistryConcurrency: 8, RegistryAuth: "anonymous"}
	f, err := os.Open(path)
	if err != nil {
		return c, err
	}
	defer f.Close()
	d := yaml.NewDecoder(f)
	d.KnownFields(true)
	if err := d.Decode(&c); err != nil {
		return c, err
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return c, fmt.Errorf("configuration must contain exactly one YAML document")
	}
	return c, c.Validate()
}

func (c Config) Validate() error {
	for key, value := range map[string]string{"interval": c.Interval, "timeout": c.Timeout} {
		d, err := time.ParseDuration(value)
		if err != nil || d < time.Second {
			return fmt.Errorf("%s must be a duration of at least 1s", key)
		}
	}
	if c.Listen == "" || c.StateFile == "" {
		return fmt.Errorf("listen and state_file must not be empty")
	}
	if c.HistoryDays < 1 || c.HistoryDays > 3650 {
		return fmt.Errorf("history_days must be between 1 and 3650")
	}
	if c.ScanConcurrency < 1 || c.ScanConcurrency > 64 {
		return fmt.Errorf("scan_concurrency must be between 1 and 64")
	}
	if c.PollConcurrency < 1 || c.PollConcurrency > 16 {
		return fmt.Errorf("poll_concurrency must be between 1 and 16")
	}
	if c.RegistryRate < 0 || c.RegistryRate > 1000 {
		return fmt.Errorf("registry_rate must be between 0 (unlimited) and 1000")
	}
	if c.RegistryConcurrency < 1 || c.RegistryConcurrency > 64 {
		return fmt.Errorf("registry_concurrency must be between 1 and 64")
	}
	if c.RegistryAuth != "" && c.RegistryAuth != "anonymous" && c.RegistryAuth != "keychain" {
		return fmt.Errorf("registry_auth must be anonymous or keychain")
	}
	if len(c.Repositories) == 0 {
		return fmt.Errorf("configure at least one repository")
	}
	seen := map[string]bool{}
	for i := range c.Repositories {
		r := &c.Repositories[i]
		repo, err := ParseRepository(r.Image)
		if err != nil {
			return fmt.Errorf("repository %q: %w", r.Image, err)
		}
		if seen[repo.Name()] {
			return fmt.Errorf("duplicate repository %q", r.Image)
		}
		seen[repo.Name()] = true
		if r.Scope != "" && r.Scope != "all" && r.Scope != "pending" {
			return fmt.Errorf("%s: scope must be all or pending", r.Image)
		}
		if r.StableAfterDays < 0 || r.StableAfterDays > 3650 {
			return fmt.Errorf("%s: stable_after_days must be between 0 and 3650", r.Image)
		}
		if r.StableBatches < 0 || r.StableBatches > 1000 {
			return fmt.Errorf("%s: stable_batches must be between 1 and 1000", r.Image)
		}
		if err := r.compileFilters(); err != nil {
			return fmt.Errorf("%s: invalid filter: %w", r.Image, err)
		}
		if r.Baseline != "" {
			if _, err := name.NewTag(repo.Name()+":"+r.Baseline, name.StrictValidation); err != nil {
				return fmt.Errorf("%s: invalid baseline tag: %w", r.Image, err)
			}
			if Version(r.Baseline) == nil {
				return fmt.Errorf("%s: baseline must be a full semantic version tag", r.Image)
			}
		}
	}
	return nil
}

func (r *Repository) compileFilters() error {
	allow, err := compileFilters(r.Allow)
	if err != nil {
		return err
	}
	deny, err := compileFilters(r.Deny)
	if err != nil {
		return err
	}
	r.compiledAllow, r.compiledDeny = allow, deny
	return nil
}

func compileFilters(patterns []string) ([]compiledFilter, error) {
	compiled := make([]compiledFilter, 0, len(patterns))
	for _, pattern := range patterns {
		re, err := regexp.Compile(pattern)
		if err != nil {
			return nil, err
		}
		compiled = append(compiled, compiledFilter{pattern: pattern, regex: re})
	}
	return compiled, nil
}

func ParseRepository(s string) (name.Repository, error) {
	if s == "" || strings.ContainsAny(s, "@?#") || strings.Contains(s, "://") {
		return name.Repository{}, fmt.Errorf("use a repository name without a tag, digest, or URL scheme")
	}
	last := s[strings.LastIndex(s, "/")+1:]
	if strings.Contains(last, ":") {
		return name.Repository{}, fmt.Errorf("configure repository names without tags")
	}
	return name.NewRepository(s, name.WeakValidation)
}

func Version(tag string) *semver.Version {
	v, err := semver.StrictNewVersion(strings.TrimPrefix(tag, "v"))
	if err != nil {
		return nil
	}
	return v
}

// Accept applies deny first, then allow, then semantic-version policy.
// Regexes are unanchored unless the configuration uses ^ and $.
func (r Repository) Accept(tag string) bool {
	if matchesAny(r.Deny, r.compiledDeny, tag) {
		return false
	}
	if len(r.Allow) > 0 {
		if !matchesAny(r.Allow, r.compiledAllow, tag) {
			return false
		}
	}
	v := Version(tag)
	if r.SemverOnly == nil || *r.SemverOnly {
		if v == nil {
			return false
		}
	}
	return v == nil || r.IncludePrereleases || v.Prerelease() == ""
}

func matchesAny(patterns []string, compiled []compiledFilter, tag string) bool {
	for i, pattern := range patterns {
		if i < len(compiled) && compiled[i].pattern == pattern {
			if compiled[i].regex.MatchString(tag) {
				return true
			}
			continue
		}
		if regexp.MustCompile(pattern).MatchString(tag) {
			return true
		}
	}
	return false
}

func CompareTags(a, b string) int {
	va, vb := Version(a), Version(b)
	if va != nil && vb != nil {
		if c := va.Compare(vb); c != 0 {
			return c
		}
	} else if va != nil {
		return 1
	} else if vb != nil {
		return -1
	}
	return strings.Compare(a, b)
}
