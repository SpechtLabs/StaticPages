package s3_client

import (
	"context"
	"sync"
	"time"

	"github.com/SpechtLabs/StaticPages/pkg/config"
	"github.com/jellydator/ttlcache/v3"
	"github.com/sierrasoftworks/humane-errors-go"
	"github.com/spechtlabs/go-otel-utils/otelzap"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
)

// How long a cached page index counts as fresh, and how long a stale one may
// still be served while it's refreshed in the background. Variables, so tests
// can shorten them.
var (
	metadataFreshFor  = 1 * time.Minute
	metadataServedFor = 1 * time.Hour
	metadataRefreshTO = 30 * time.Second
)

// cachedIndex is a page index and when it was read from the bucket.
type cachedIndex struct {
	index     PageIndex
	fetchedAt time.Time
}

// metadataCache holds each page's index. An entry is fresh for
// metadataFreshFor; after that it is still served, but the request that finds
// it stale starts a refresh in the background, so no request waits on the
// bucket for an index it already has. An entry nobody asks for expires after
// metadataServedFor. It's built, and its expiry loop started, on first use.
var metadataCache = sync.OnceValue(newMetadataCache)

// refreshing holds the domains whose index is being refreshed, so a burst of
// requests on a stale entry starts one refresh, not one each; refreshes tracks
// the refreshes running.
var (
	refreshing sync.Map
	refreshes  sync.WaitGroup
)

// now is the clock the cache reads; tests may replace it.
var now = time.Now

// GetPageMetadata returns the page's index of published commits: from the
// cache when it has one, fresh or stale, and from the page's bucket when it
// doesn't.
func GetPageMetadata(ctx context.Context, page *config.Page) (PageIndex, humane.Error) {
	cache := metadataCache()

	if item := cache.Get(page.Domain); item != nil {
		cached := item.Value()
		if now().Sub(cached.fetchedAt) > metadataFreshFor {
			refreshPageMetadata(ctx, page)
		}
		return cached.index, nil
	}

	// No cached index: this request has to wait for the bucket.
	metadata, err := NewS3PageClient(page).DownloadPageIndex(ctx)
	if err != nil {
		return nil, humane.Wrap(err, "unable to get page metadata",
			"Make sure the bucket exists and you have access to it.",
			"Make sure the page index exists and you have access to it.",
		)
	}

	cache.Set(page.Domain, cachedIndex{index: metadata, fetchedAt: now()}, ttlcache.DefaultTTL)
	return metadata, nil
}

// refreshPageMetadata reads the page's index again in the background and
// replaces the cached one. A failed refresh keeps the stale index and is
// retried by the next request that finds it stale.
func refreshPageMetadata(ctx context.Context, page *config.Page) {
	span := trace.SpanFromContext(ctx)

	if _, running := refreshing.LoadOrStore(page.Domain, struct{}{}); running {
		span.SetAttributes(attribute.String("page_index.cache", "stale_refresh_running"))
		return
	}
	span.SetAttributes(attribute.String("page_index.cache", "stale_refresh_started"))

	// The request may finish before the refresh does: keep its trace and
	// logger, not its cancellation. The refresh ends with its own timeout.
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), metadataRefreshTO)

	refreshes.Go(func() {
		defer refreshing.Delete(page.Domain)
		defer cancel()

		metadata, err := NewS3PageClient(page).DownloadPageIndex(refreshCtx)
		if err != nil {
			otelzap.L().Ctx(refreshCtx).Warn("refreshing page metadata failed; serving the stale index",
				zap.String("domain", page.Domain.String()), zap.Error(err))
			return
		}

		metadataCache().Set(page.Domain, cachedIndex{index: metadata, fetchedAt: now()}, ttlcache.DefaultTTL)
	})
}

// InvalidatePageMetadata drops the page's cached index, so the next request
// reads the one an upload just wrote.
func InvalidatePageMetadata(page *config.Page) {
	metadataCache().Delete(page.Domain)
}

func newMetadataCache() *ttlcache.Cache[config.DomainScope, cachedIndex] {
	cache := ttlcache.New[config.DomainScope, cachedIndex](
		ttlcache.WithTTL[config.DomainScope, cachedIndex](metadataServedFor),
		// Freshness is fetchedAt's job; a hit mustn't extend the entry.
		ttlcache.WithDisableTouchOnHit[config.DomainScope, cachedIndex](),
	)

	// Set up some debug logging
	cache.OnInsertion(func(ctx context.Context, item *ttlcache.Item[config.DomainScope, cachedIndex]) {
		otelzap.L().Ctx(ctx).Debug("Page metadata inserted", zap.String("domain", item.Key().String()))
	})

	cache.OnEviction(func(ctx context.Context, reason ttlcache.EvictionReason, item *ttlcache.Item[config.DomainScope, cachedIndex]) {
		switch reason {
		case ttlcache.EvictionReasonExpired:
			otelzap.L().Ctx(ctx).Debug("Page metadata expired", zap.String("domain", item.Key().String()))

		case ttlcache.EvictionReasonDeleted:
			otelzap.L().Ctx(ctx).Debug("Page metadata deleted", zap.String("domain", item.Key().String()))

		case ttlcache.EvictionReasonCapacityReached:
			otelzap.L().Ctx(ctx).Warn("Page metadata cache capacity reached", zap.String("domain", item.Key().String()))
		}
	})

	// starts automatic expired item deletion, for the life of the process
	go cache.Start()

	return cache
}
