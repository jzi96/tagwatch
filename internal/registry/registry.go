// Package registry uses the standard OCI/Docker Distribution API, not vendor APIs.
package registry

import (
	"context"
	"fmt"
	"net/http"
	"sync"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// Client shares one registry session (ping and bearer tokens per repository) across
// all requests until Reset is called. Use a pointer; the zero value is ready to use.
type Client struct {
	// Transport overrides the base HTTP transport, mainly for tests.
	Transport http.RoundTripper

	mu     sync.Mutex
	puller *remote.Puller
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
	opts := []remote.Option{remote.WithAuth(authn.Anonymous), remote.WithUserAgent("tagwatch")}
	if c.Transport != nil {
		opts = append(opts, remote.WithTransport(c.Transport))
	}
	p, err := remote.NewPuller(opts...)
	if err != nil {
		return nil, err
	}
	c.puller = p
	return p, nil
}

func (c *Client) options(ctx context.Context) ([]remote.Option, error) {
	p, err := c.session()
	if err != nil {
		return nil, err
	}
	// Reuse skips per-call auth/transport setup; the call's context and platform still apply.
	return []remote.Option{remote.WithContext(ctx), remote.Reuse(p)}, nil
}

func (c *Client) Tags(ctx context.Context, repo name.Repository) ([]string, error) {
	opts, err := c.options(ctx)
	if err != nil {
		return nil, err
	}
	// remote.List follows paginated tag lists and performs anonymous bearer-token exchange.
	return remote.List(repo, opts...)
}

func (c *Client) Digest(ctx context.Context, repo name.Repository, tag string) (string, error) {
	opts, err := c.options(ctx)
	if err != nil {
		return "", err
	}
	ref := repo.Tag(tag)
	desc, err := remote.Head(ref, opts...)
	if err == nil {
		return desc.Digest.String(), nil
	}
	// Some registries do not implement HEAD correctly. GET only downloads a manifest,
	// never filesystem layers.
	got, getErr := remote.Get(ref, opts...)
	if getErr != nil {
		return "", fmt.Errorf("manifest %s: %w", ref.Name(), getErr)
	}
	return got.Digest.String(), nil
}

// ConfigDigest resolves the platform manifest and returns its config digest.
// Docker's image ID is a config digest, NOT an index or manifest digest.
func (c *Client) ConfigDigest(ctx context.Context, repo name.Repository, tag string, platform v1.Platform) (string, error) {
	opts, err := c.options(ctx)
	if err != nil {
		return "", err
	}
	image, err := remote.Image(repo.Tag(tag), append(opts, remote.WithPlatform(platform))...)
	if err != nil {
		return "", err
	}
	hash, err := image.ConfigName()
	if err != nil {
		return "", err
	}
	return hash.String(), nil
}
