package registry

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
)

func TestPaginationAndManifestFallback(t *testing.T) {
	configJSON := `{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":[]}}`
	configHash := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(configJSON)))
	manifest := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},"layers":[]}`, configHash, len(configJSON))
	want := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(manifest)))
	var pages, gets atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/":
			w.WriteHeader(200)
		case strings.HasSuffix(r.URL.Path, "/tags/list"):
			pages.Add(1)
			if r.URL.Query().Get("last") == "" {
				w.Header().Set("Link", `</v2/team/image/tags/list?n=1&last=1.0.0>; rel="next"`)
				fmt.Fprint(w, `{"name":"team/image","tags":["1.0.0"]}`)
			} else {
				fmt.Fprint(w, `{"name":"team/image","tags":["1.1.0"]}`)
			}
		case strings.HasSuffix(r.URL.Path, "/blobs/"+configHash):
			fmt.Fprint(w, configJSON)
		case strings.Contains(r.URL.Path, "/manifests/"):
			if r.Method == http.MethodHead {
				w.WriteHeader(405)
				return
			}
			gets.Add(1)
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			fmt.Fprint(w, manifest)
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	repo, err := name.NewRepository(strings.TrimPrefix(server.URL, "http://")+"/team/image", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{}
	tags, err := c.Tags(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(tags) != 2 || pages.Load() != 2 {
		t.Fatalf("pagination: %v %d", tags, pages.Load())
	}
	digest, err := c.Digest(context.Background(), repo, "1.0.0")
	if err != nil || digest != want || gets.Load() != 1 {
		t.Fatalf("digest=%s, err=%v, GETs=%d", digest, err, gets.Load())
	}
	config, err := c.ConfigDigest(context.Background(), repo, "1.0.0", v1.Platform{OS: "linux", Architecture: "amd64"})
	if err != nil || config != configHash {
		t.Fatalf("config=%s, err=%v", config, err)
	}
}

func TestMultiPlatformConfigDigest(t *testing.T) {
	const manifestType = "application/vnd.oci.image.manifest.v1+json"
	const indexType = "application/vnd.oci.image.index.v1+json"
	type document struct{ body, mediaType string }
	documents := map[string]document{}
	var descriptors []string
	configs := map[string]string{}
	for _, arch := range []string{"amd64", "arm64"} {
		configJSON := fmt.Sprintf(`{"architecture":%q,"os":"linux","rootfs":{"type":"layers","diff_ids":[]}}`, arch)
		configHash := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(configJSON)))
		configs[arch] = configHash
		manifest := fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},"layers":[]}`, manifestType, configHash, len(configJSON))
		manifestHash := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(manifest)))
		documents["/v2/team/image/blobs/"+configHash] = document{configJSON, "application/vnd.oci.image.config.v1+json"}
		documents["/v2/team/image/manifests/"+manifestHash] = document{manifest, manifestType}
		descriptors = append(descriptors, fmt.Sprintf(`{"mediaType":%q,"digest":%q,"size":%d,"platform":{"os":"linux","architecture":%q}}`, manifestType, manifestHash, len(manifest), arch))
	}
	index := fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"manifests":[%s]}`, indexType, strings.Join(descriptors, ","))
	documents["/v2/team/image/manifests/1.0.0"] = document{index, indexType}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/" {
			return
		}
		doc, exists := documents[r.URL.Path]
		if !exists {
			t.Errorf("unexpected request (no layers should be pulled): %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", doc.mediaType)
		w.Header().Set("Docker-Content-Digest", fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(doc.body))))
		w.Header().Set("Content-Length", fmt.Sprint(len(doc.body)))
		fmt.Fprint(w, doc.body)
	}))
	defer server.Close()
	repo, err := name.NewRepository(strings.TrimPrefix(server.URL, "http://")+"/team/image", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	client := &Client{}
	for _, arch := range []string{"amd64", "arm64"} {
		got, err := client.ConfigDigest(context.Background(), repo, "1.0.0", v1.Platform{OS: "linux", Architecture: arch})
		if err != nil || got != configs[arch] {
			t.Fatalf("platform %s: config=%s want=%s error=%v", arch, got, configs[arch], err)
		}
	}
	if _, err := client.ConfigDigest(context.Background(), repo, "1.0.0", v1.Platform{OS: "linux", Architecture: "s390x"}); err == nil {
		t.Fatal("missing platform must not silently use the host platform")
	}
	got, err := client.Digest(context.Background(), repo, "1.0.0")
	want := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(index)))
	if err != nil || got != want {
		t.Fatalf("index digest=%s want=%s error=%v", got, want, err)
	}
}

func TestSessionIsSharedUntilReset(t *testing.T) {
	var pings, tokens, heads atomic.Int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/" {
			pings.Add(1)
		}
		switch {
		case r.URL.Path == "/token":
			tokens.Add(1)
			fmt.Fprint(w, `{"token":"public-token","expires_in":300}`)
			return
		case r.Header.Get("Authorization") != "Bearer public-token":
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="test"`, server.URL))
			w.WriteHeader(401)
			return
		case strings.HasSuffix(r.URL.Path, "/tags/list"):
			fmt.Fprint(w, `{"name":"team/image","tags":["1.0.0","1.1.0","1.2.0"]}`)
		case strings.Contains(r.URL.Path, "/manifests/"):
			heads.Add(1)
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			w.Header().Set("Content-Length", "2")
			w.Header().Set("Docker-Content-Digest", "sha256:"+strings.Repeat("a", 64))
		}
	}))
	defer server.Close()
	repo, _ := name.NewRepository(strings.TrimPrefix(server.URL, "http://")+"/team/image", name.Insecure)
	c := &Client{}
	poll := func() {
		tags, err := c.Tags(context.Background(), repo)
		if err != nil {
			t.Fatal(err)
		}
		for _, tag := range tags {
			if _, err := c.Digest(context.Background(), repo, tag); err != nil {
				t.Fatal(err)
			}
		}
	}
	poll()
	if pings.Load() != 1 || tokens.Load() != 1 || heads.Load() != 3 {
		t.Fatalf("pings=%d tokens=%d heads=%d, want one session for 4 calls", pings.Load(), tokens.Load(), heads.Load())
	}
	c.Reset()
	poll()
	if pings.Load() != 2 || tokens.Load() != 2 {
		t.Fatalf("pings=%d tokens=%d, want a fresh session after Reset", pings.Load(), tokens.Load())
	}
}

func TestAnonymousBearerExchange(t *testing.T) {
	var tokenRequests atomic.Int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			tokenRequests.Add(1)
			if r.Header.Get("Authorization") != "" {
				t.Error("unexpected stored credentials")
			}
			fmt.Fprint(w, `{"token":"public-token","expires_in":300}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer public-token" {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="test",scope="repository:team/image:pull"`, server.URL))
			w.WriteHeader(401)
			return
		}
		if r.URL.Path == "/v2/" {
			return
		}
		fmt.Fprint(w, `{"name":"team/image","tags":["1.0.0"]}`)
	}))
	defer server.Close()
	repo, _ := name.NewRepository(strings.TrimPrefix(server.URL, "http://")+"/team/image", name.Insecure)
	tags, err := (&Client{}).Tags(context.Background(), repo)
	if err != nil || len(tags) != 1 || tokenRequests.Load() == 0 {
		t.Fatalf("tags=%v err=%v tokens=%d", tags, err, tokenRequests.Load())
	}
}

func TestThrottlingBlocksRegistry(t *testing.T) {
	var requests, manifests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch {
		case r.URL.Path == "/v2/":
		case strings.HasSuffix(r.URL.Path, "/tags/list"):
			fmt.Fprint(w, `{"name":"team/image","tags":["1.0.0"]}`)
		case strings.Contains(r.URL.Path, "/manifests/"):
			manifests.Add(1)
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
		}
	}))
	defer server.Close()
	repo, _ := name.NewRepository(strings.TrimPrefix(server.URL, "http://")+"/team/image", name.Insecure)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	c := &Client{Now: func() time.Time { return now }}

	_, err := c.Digest(context.Background(), repo, "1.0.0")
	var throttled *ThrottledError
	if !errors.As(err, &throttled) || !throttled.Until.Equal(now.Add(120*time.Second)) {
		t.Fatalf("err=%v, want ThrottledError honoring Retry-After", err)
	}
	if manifests.Load() != 1 {
		t.Fatalf("manifest requests=%d, want one HEAD without retry or GET fallback", manifests.Load())
	}
	before := requests.Load()
	if _, err := c.Tags(context.Background(), repo); !errors.As(err, &throttled) || requests.Load() != before {
		t.Fatalf("blocked registry contacted: err=%v requests=%d->%d", err, before, requests.Load())
	}
	now = now.Add(121 * time.Second)
	if _, err := c.Tags(context.Background(), repo); err != nil {
		t.Fatalf("registry still blocked after Retry-After: %v", err)
	}
}

func TestRequestsAreLimitedPerHost(t *testing.T) {
	var inFlight, peak, heads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/manifests/") {
			return
		}
		heads.Add(1)
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
		w.Header().Set("Content-Length", "2")
		w.Header().Set("Docker-Content-Digest", "sha256:"+strings.Repeat("a", 64))
	}))
	defer server.Close()
	repo, _ := name.NewRepository(strings.TrimPrefix(server.URL, "http://")+"/team/image", name.Insecure)
	c := &Client{RequestsPerSecond: 40, MaxConcurrent: 2}
	start := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.Digest(context.Background(), repo, "1.0.0"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if peak.Load() > 2 || heads.Load() != 8 {
		t.Fatalf("peak=%d heads=%d, want at most 2 concurrent of 8", peak.Load(), heads.Load())
	}
	// 9 requests (ping + 8 HEAD) at 40/s with burst 1 need at least 200ms.
	if elapsed := time.Since(start); elapsed < 180*time.Millisecond {
		t.Fatalf("requests finished in %v, rate limit not applied", elapsed)
	}
}

func TestKeychainCredentialsAreSentToTokenService(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			if user, pass, ok := r.BasicAuth(); !ok || user != "robot" || pass != "secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, `{"token":"private-token","expires_in":300}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer private-token" {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="test"`, server.URL))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/v2/" {
			return
		}
		fmt.Fprint(w, `{"name":"team/image","tags":["1.0.0"]}`)
	}))
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")
	dir := t.TempDir()
	credentials := base64.StdEncoding.EncodeToString([]byte("robot:secret"))
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(fmt.Sprintf(`{"auths":{%q:{"auth":%q}}}`, host, credentials)), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", dir)
	repo, _ := name.NewRepository(host+"/team/image", name.Insecure)

	if _, err := (&Client{}).Tags(context.Background(), repo); err == nil {
		t.Fatal("anonymous client used stored credentials")
	}
	tags, err := (&Client{Keychain: authn.DefaultKeychain}).Tags(context.Background(), repo)
	if err != nil || len(tags) != 1 {
		t.Fatalf("tags=%v err=%v", tags, err)
	}
}
