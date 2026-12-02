// Package registry uses the standard OCI/Docker Distribution API, not vendor APIs.
// Access is anonymous unless a Keychain is configured.
package registry

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"golang.org/x/time/rate"
)

const (
	// defaultThrottle applies when a registry throttles without a usable Retry-After.
	defaultThrottle = 5 * time.Minute
	maxThrottle     = 24 * time.Hour
)

// retryStatusCodes are the library defaults minus 429: retrying a rate limit within
// seconds only consumes more quota. Throttling is handled by blocking the registry.
var retryStatusCodes = []int{
	http.StatusRequestTimeout, http.StatusInternalServerError, http.StatusBadGateway,
	http.StatusServiceUnavailable, http.StatusGatewayTimeout, 499, 522,
}

// ThrottledError reports that a registry asked for fewer requests. No request is sent
// to that registry before Until.
type ThrottledError struct {
	Registry string
	Until    time.Time
	Err      error
}

func (e *ThrottledError) Error() string {
	msg := fmt.Sprintf("registry %s is throttling requests; next attempt after %s", e.Registry, e.Until.UTC().Format(time.RFC3339))
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

func (e *ThrottledError) Unwrap() error { return e.Err }

// RetryAt lets callers recognize throttling without importing this package.
func (e *ThrottledError) RetryAt() time.Time { return e.Until }

// Client shares one registry session (ping and bearer tokens per repository) across
// all requests until Reset is called. Use a pointer; the zero value is ready to use.
type Client struct {
	// Transport overrides the base HTTP transport, mainly for tests.
	Transport http.RoundTripper
	// Keychain supplies registry credentials; nil means anonymous access. Registries
	// without stored credentials are accessed anonymously either way.
	Keychain authn.Keychain
	// Now overrides the clock, mainly for tests.
	Now func() time.Time
	// RequestsPerSecond and MaxConcurrent limit HTTP requests per host (registry and
	// token service separately), shared by all repositories and kept across polls.
	// Zero means unlimited.
	RequestsPerSecond float64
	MaxConcurrent     int

	mu      sync.Mutex
	puller  *remote.Puller
	blocked map[string]time.Time // registry host -> no requests before
	hints   map[string]time.Time // request host -> last Retry-After
	limits  map[string]*hostLimit
}

type hostLimit struct {
	slots chan struct{}
	rate  *rate.Limiter
}

func (c *Client) hostLimit(host string) *hostLimit {
	c.mu.Lock()
	defer c.mu.Unlock()
	if l, ok := c.limits[host]; ok {
		return l
	}
	l := &hostLimit{}
	if c.MaxConcurrent > 0 {
		l.slots = make(chan struct{}, c.MaxConcurrent)
	}
	if c.RequestsPerSecond > 0 {
		l.rate = rate.NewLimiter(rate.Limit(c.RequestsPerSecond), 1)
	}
	if c.limits == nil {
		c.limits = map[string]*hostLimit{}
	}
	c.limits[host] = l
	return l
}

// limiter sits below the library's retry transport, so retries are limited as well.
// A slot is held until the response headers arrive: the retry transport replaces
// bodies of retried responses without closing them, so waiting for Close could leak.
type limiter struct {
	inner  http.RoundTripper
	client *Client
}

func (l limiter) RoundTrip(req *http.Request) (*http.Response, error) {
	h := l.client.hostLimit(req.URL.Host)
	ctx := req.Context()
	if h.slots != nil {
		select {
		case h.slots <- struct{}{}:
			defer func() { <-h.slots }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if h.rate != nil {
		if err := h.rate.Wait(ctx); err != nil {
			return nil, err
		}
	}
	return l.inner.RoundTrip(req)
}

// Reset drops the shared session, so the next request starts with a fresh ping and
// token exchange. The monitor calls it once per poll to keep tokens short-lived.
func (c *Client) Reset() {
	c.mu.Lock()
	c.puller = nil
	c.mu.Unlock()
}

func (c *Client) session() (*remote.Puller, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.puller != nil {
		return c.puller, nil
	}
	base := c.Transport
	if base == nil {
		base = remote.DefaultTransport
	}
	auth := remote.WithAuth(authn.Anonymous)
	if c.Keychain != nil {
		auth = remote.WithAuthFromKeychain(c.Keychain)
	}
	opts := []remote.Option{
		auth, remote.WithUserAgent("tagwatch"),
		remote.WithTransport(limiter{observer{base, c}, c}), remote.WithRetryStatusCodes(retryStatusCodes...),
	}
	p, err := remote.NewPuller(opts...)
	if err != nil {
		return nil, err
	}
	c.puller = p
	return p, nil
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// observer records Retry-After hints. It sits below the library's retry transport,
// so it sees every attempt.
type observer struct {
	inner  http.RoundTripper
	client *Client
}

func (o observer) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := o.inner.RoundTrip(req)
	if err == nil && (res.StatusCode == http.StatusTooManyRequests || res.StatusCode == http.StatusServiceUnavailable) {
		if until, ok := retryAfter(res.Header.Get("Retry-After"), o.client.now()); ok {
			o.client.mu.Lock()
			if o.client.hints == nil {
				o.client.hints = map[string]time.Time{}
			}
			o.client.hints[req.URL.Host] = until
			o.client.mu.Unlock()
		}
	}
	return res, err
}

// retryAfter parses delay-seconds or an HTTP date.
func retryAfter(value string, now time.Time) (time.Time, bool) {
	if value == "" {
		return time.Time{}, false
	}
	if seconds, err := strconv.Atoi(value); err == nil && seconds >= 0 {
		return now.Add(time.Duration(seconds) * time.Second), true
	}
	if t, err := http.ParseTime(value); err == nil {
		return t, true
	}
	return time.Time{}, false
}

// throttled returns an error without network access while the registry is blocked.
func (c *Client) throttled(repo name.Repository) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if until, ok := c.blocked[repo.RegistryStr()]; ok {
		if c.now().Before(until) {
			return &ThrottledError{Registry: repo.RegistryStr(), Until: until}
		}
		delete(c.blocked, repo.RegistryStr())
	}
	return nil
}

// classify turns a rate-limit response into a ThrottledError and blocks the registry.
// A 503 counts as throttling only when it carried Retry-After.
func (c *Client) classify(repo name.Repository, err error) error {
	var terr *transport.Error
	if err == nil || !errors.As(err, &terr) {
		return err
	}
	host := ""
	if terr.Request != nil && terr.Request.URL != nil {
		host = terr.Request.URL.Host
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	hint, hinted := c.hints[host]
	if !isRateLimit(terr) && !(terr.StatusCode == http.StatusServiceUnavailable && hinted) {
		return err
	}
	now := c.now()
	until := now.Add(defaultThrottle)
	if hinted && hint.After(now) {
		until = hint
	}
	if until.After(now.Add(maxThrottle)) {
		until = now.Add(maxThrottle)
	}
	if c.blocked == nil {
		c.blocked = map[string]time.Time{}
	}
	if until.After(c.blocked[repo.RegistryStr()]) {
		c.blocked[repo.RegistryStr()] = until
	}
	return &ThrottledError{Registry: repo.RegistryStr(), Until: c.blocked[repo.RegistryStr()], Err: err}
}

func isRateLimit(terr *transport.Error) bool {
	if terr.StatusCode == http.StatusTooManyRequests {
		return true
	}
	for _, d := range terr.Errors {
		if d.Code == transport.TooManyRequestsErrorCode {
			return true
		}
	}
	return false
}

// headBroken reports whether a failed HEAD may succeed as GET. Throttling, auth and
// server errors would fail again, and a GET can count against pull quotas.
func headBroken(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var terr *transport.Error
	if !errors.As(err, &terr) {
		return true // For example missing Content-Type or Docker-Content-Digest headers.
	}
	switch {
	case isRateLimit(terr), terr.StatusCode == http.StatusUnauthorized, terr.StatusCode == http.StatusForbidden, terr.StatusCode >= 500:
		return false
	}
	return true
}

func (c *Client) options(ctx context.Context, repo name.Repository) ([]remote.Option, error) {
	if err := c.throttled(repo); err != nil {
		return nil, err
	}
	p, err := c.session()
	if err != nil {
		return nil, err
	}
	// Reuse skips per-call auth/transport setup; the call's context and platform still apply.
	return []remote.Option{remote.WithContext(ctx), remote.Reuse(p)}, nil
}

func (c *Client) Tags(ctx context.Context, repo name.Repository) ([]string, error) {
	opts, err := c.options(ctx, repo)
	if err != nil {
		return nil, err
	}
	// remote.List follows paginated tag lists and performs the bearer-token exchange.
	tags, err := remote.List(repo, opts...)
	return tags, c.classify(repo, err)
}

func (c *Client) Digest(ctx context.Context, repo name.Repository, tag string) (string, error) {
	opts, err := c.options(ctx, repo)
	if err != nil {
		return "", err
	}
	ref := repo.Tag(tag)
	desc, err := remote.Head(ref, opts...)
	if err == nil {
		return desc.Digest.String(), nil
	}
	if !headBroken(err) {
		return "", c.classify(repo, fmt.Errorf("manifest %s: %w", ref.Name(), err))
	}
	// Some registries do not implement HEAD correctly. GET only downloads a manifest,
	// never filesystem layers.
	got, getErr := remote.Get(ref, opts...)
	if getErr != nil {
		return "", c.classify(repo, fmt.Errorf("manifest %s: %w", ref.Name(), getErr))
	}
	return got.Digest.String(), nil
}

// ConfigDigest resolves the platform manifest and returns its config digest.
// Docker's image ID is a config digest, NOT an index or manifest digest.
func (c *Client) ConfigDigest(ctx context.Context, repo name.Repository, tag string, platform v1.Platform) (string, error) {
	opts, err := c.options(ctx, repo)
	if err != nil {
		return "", err
	}
	image, err := remote.Image(repo.Tag(tag), append(opts, remote.WithPlatform(platform))...)
	if err != nil {
		return "", c.classify(repo, err)
	}
	hash, err := image.ConfigName()
	if err != nil {
		return "", c.classify(repo, err)
	}
	return hash.String(), nil
}
