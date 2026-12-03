package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SpechtLabs/StaticPages/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// countingBackend answers HEAD probes with status(path) and counts them.
func countingBackend(t *testing.T, status func(path string) int) (*url.URL, *atomic.Int32) {
	t.Helper()

	var heads atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			heads.Add(1)
		}
		w.WriteHeader(status(r.URL.Path))
	}))
	t.Cleanup(backend.Close)

	backendURL, err := url.Parse(backend.URL)
	require.NoError(t, err)

	return backendURL, &heads
}

func lookupTestPage(backendURL *url.URL) *config.Page {
	return &config.Page{
		Domain: config.FromString("example.com"),
		Proxy: config.PageProxy{
			URL:        config.EnvValue(backendURL.String()),
			SearchPath: []string{".html", "/index.html"},
		},
	}
}

func TestLookupPathCachesFoundPath(t *testing.T) {
	initLogger()

	backendURL, heads := countingBackend(t, func(path string) int {
		if path == "/abc123/page.html" {
			return http.StatusOK
		}
		return http.StatusNotFound
	})
	p := NewProxy(config.StaticPagesConfig{})
	page := lookupTestPage(backendURL)

	first, herr := p.lookupPath(context.Background(), page, "example.com", backendURL, "abc123/page")
	require.NoError(t, herr)
	assert.Equal(t, "/abc123/page.html", first)
	probed := heads.Load()
	require.Positive(t, probed, "the first lookup probes the backend")

	second, herr := p.lookupPath(context.Background(), page, "example.com", backendURL, "abc123/page")
	require.NoError(t, herr)
	assert.Equal(t, first, second)
	assert.Equal(t, probed, heads.Load(), "the second lookup is answered from the cache")
}

func TestLookupPathCachesDefinitiveNotFound(t *testing.T) {
	initLogger()

	backendURL, heads := countingBackend(t, func(string) int { return http.StatusNotFound })
	p := NewProxy(config.StaticPagesConfig{})
	page := lookupTestPage(backendURL)

	_, herr := p.lookupPath(context.Background(), page, "example.com", backendURL, "abc123/admin.php")
	require.Error(t, herr)
	probed := heads.Load()

	_, herr = p.lookupPath(context.Background(), page, "example.com", backendURL, "abc123/admin.php")
	require.Error(t, herr)
	assert.Equal(t, probed, heads.Load(), "a path every candidate 404s is remembered")
}

func TestLookupPathDoesNotCacheOriginErrors(t *testing.T) {
	initLogger()

	backendURL, heads := countingBackend(t, func(string) int { return http.StatusInternalServerError })
	p := NewProxy(config.StaticPagesConfig{})
	page := lookupTestPage(backendURL)

	_, herr := p.lookupPath(context.Background(), page, "example.com", backendURL, "abc123/page")
	require.Error(t, herr)
	probed := heads.Load()

	_, herr = p.lookupPath(context.Background(), page, "example.com", backendURL, "abc123/page")
	require.Error(t, herr)
	assert.Greater(t, heads.Load(), probed, "an origin error isn't a 404: the next lookup probes again")
}

func TestLookupPathNotFoundExpires(t *testing.T) {
	initLogger()

	saved := lookupNotFoundTTL
	lookupNotFoundTTL = 50 * time.Millisecond
	t.Cleanup(func() { lookupNotFoundTTL = saved })

	var exists atomic.Bool
	backendURL, _ := countingBackend(t, func(path string) int {
		if exists.Load() && path == "/abc123/new.html" {
			return http.StatusOK
		}
		return http.StatusNotFound
	})
	p := NewProxy(config.StaticPagesConfig{})
	page := lookupTestPage(backendURL)

	_, herr := p.lookupPath(context.Background(), page, "example.com", backendURL, "abc123/new")
	require.Error(t, herr)

	// The same commit is uploaded again, with the file.
	exists.Store(true)
	_, herr = p.lookupPath(context.Background(), page, "example.com", backendURL, "abc123/new")
	require.Error(t, herr, "within the not-found TTL the cached answer stands")

	time.Sleep(80 * time.Millisecond)
	found, herr := p.lookupPath(context.Background(), page, "example.com", backendURL, "abc123/new")
	require.NoError(t, herr)
	assert.Equal(t, "/abc123/new.html", found)
}

func TestLookupCacheKeyDependsOnSearchPaths(t *testing.T) {
	backendURL, err := url.Parse("https://origin.example")
	require.NoError(t, err)

	page := lookupTestPage(backendURL)
	other := lookupTestPage(backendURL)
	other.Proxy.SearchPath = []string{".htm"}

	assert.NotEqual(t,
		lookupCacheKey(page, backendURL, "abc123/page"),
		lookupCacheKey(other, backendURL, "abc123/page"))
}
