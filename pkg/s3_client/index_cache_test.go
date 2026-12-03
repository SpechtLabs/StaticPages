package s3_client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SpechtLabs/StaticPages/pkg/config"
	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A stale index is served at once and refreshed in the background, by one
// refresh however many requests find it stale.
func TestGetPageMetadataServesStaleWhileRefreshing(t *testing.T) {
	backend := s3mem.New()
	require.NoError(t, backend.CreateBucket("test"))

	var gets atomic.Int32
	s3 := gofakes3.New(backend, gofakes3.WithHostBucket(false)).Server()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			gets.Add(1)
		}
		s3.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	saved := metadataFreshFor
	metadataFreshFor = 50 * time.Millisecond
	t.Cleanup(func() { metadataFreshFor = saved })

	site := &config.Page{
		Domain: config.FromString("stale.example"),
		Bucket: config.BucketConfig{
			URL: config.EnvValue(server.URL), Name: "test",
			ApplicationID: "test", Secret: "test", Region: "test",
		},
		Git: config.GitConfig{Repository: "spechtlabs/stale"},
	}
	t.Cleanup(func() { InvalidatePageMetadata(site) })
	ctx := context.Background()
	client := NewS3PageClient(site)

	index := PageIndex{"old111": NewPageCommitMetadata("spechtlabs/stale", "old111", "main", "", time.Now())}
	require.NoError(t, client.UploadPageIndex(ctx, index))

	first, herr := GetPageMetadata(ctx, site)
	require.NoError(t, herr)
	assert.Contains(t, first, "old111")

	// A new commit is published, and the cached index goes stale.
	index["new222"] = NewPageCommitMetadata("spechtlabs/stale", "new222", "main", "", time.Now())
	require.NoError(t, client.UploadPageIndex(ctx, index))
	time.Sleep(80 * time.Millisecond)
	before := gets.Load()

	for range 5 {
		stale, herr := GetPageMetadata(ctx, site)
		require.NoError(t, herr)
		assert.NotContains(t, stale, "new222", "a stale index is served without waiting for the bucket")
	}

	require.Eventually(t, func() bool {
		fresh, herr := GetPageMetadata(ctx, site)
		return herr == nil && fresh["new222"] != nil
	}, 2*time.Second, 10*time.Millisecond, "the background refresh replaces the stale index")

	assert.Equal(t, int32(1), gets.Load()-before, "five requests on a stale index start one refresh")
}

// A refresh that fails keeps the stale index, and the next stale read tries
// again.
func TestGetPageMetadataKeepsStaleIndexWhenRefreshFails(t *testing.T) {
	backend := s3mem.New()
	require.NoError(t, backend.CreateBucket("test"))

	var failing atomic.Bool
	s3 := gofakes3.New(backend, gofakes3.WithHostBucket(false)).Server()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failing.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		s3.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	saved := metadataFreshFor
	metadataFreshFor = 20 * time.Millisecond
	t.Cleanup(func() { metadataFreshFor = saved })

	site := &config.Page{
		Domain: config.FromString("failing.example"),
		Bucket: config.BucketConfig{
			URL: config.EnvValue(server.URL), Name: "test",
			ApplicationID: "test", Secret: "test", Region: "test",
		},
		Git: config.GitConfig{Repository: "spechtlabs/failing"},
	}
	t.Cleanup(func() { InvalidatePageMetadata(site) })
	ctx := context.Background()

	index := PageIndex{"keep111": NewPageCommitMetadata("spechtlabs/failing", "keep111", "main", "", time.Now())}
	require.NoError(t, NewS3PageClient(site).UploadPageIndex(ctx, index))

	_, herr := GetPageMetadata(ctx, site)
	require.NoError(t, herr)

	failing.Store(true)
	time.Sleep(40 * time.Millisecond)

	stale, herr := GetPageMetadata(ctx, site)
	require.NoError(t, herr, "a stale index is served even though the bucket fails")
	assert.Contains(t, stale, "keep111")

	refreshes.Wait()
	again, herr := GetPageMetadata(ctx, site)
	require.NoError(t, herr)
	assert.Contains(t, again, "keep111", "the failed refresh kept the stale index")
}
