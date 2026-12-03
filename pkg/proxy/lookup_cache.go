package proxy

import (
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/SpechtLabs/StaticPages/pkg/config"
	"github.com/jellydator/ttlcache/v3"
)

// How long lookupPath remembers what it found, and how many lookups it keeps.
// Variables, so tests can shorten them.
//
// A lookup path names a commit (it contains the commit SHA), and a commit's
// files don't change once uploaded, so a path found there stays found: those
// are kept for an hour. A path not found is kept for less, because the same
// commit can be uploaded again with more files, and only the replica that
// took the upload learns of it.
var (
	lookupFoundTTL    = 1 * time.Hour
	lookupNotFoundTTL = 5 * time.Minute
	lookupCacheSize   = uint64(10_000)
)

// cachedLookup is what lookupPath settled for one target path.
type cachedLookup struct {
	// path is the resolved candidate, with a leading /; empty when not found.
	path  string
	found bool
}

// newLookupCache builds the cache of settled lookups. Expired entries count as
// missing on Get, and the capacity bounds it, so it needs no expiry loop.
func newLookupCache() *ttlcache.Cache[string, cachedLookup] {
	return ttlcache.New[string, cachedLookup](
		ttlcache.WithCapacity[string, cachedLookup](lookupCacheSize),
		// An entry's lifetime is fixed when it's set: a not-found path that
		// bots keep asking for must still expire on time.
		ttlcache.WithDisableTouchOnHit[string, cachedLookup](),
	)
}

// lookupCacheKey identifies a lookup by everything its candidates depend on:
// the backend, the target path, and the page's search paths.
func lookupCacheKey(page *config.Page, backendURL *url.URL, targetPath string) string {
	var b strings.Builder
	b.WriteString(backendURL.String())
	b.WriteByte(0)
	b.WriteString(targetPath)
	b.WriteByte(0)
	b.WriteString(strconv.FormatBool(page.Proxy.Path.String() == ""))
	for _, searchPath := range page.Proxy.SearchPath {
		b.WriteByte(0)
		b.WriteString(searchPath)
	}

	return b.String()
}

// cachedLookupFor returns the settled lookup for key, if there is one.
func (p *Proxy) cachedLookupFor(key string) (cachedLookup, bool) {
	if p.lookups == nil {
		return cachedLookup{}, false
	}

	item := p.lookups.Get(key)
	if item == nil {
		return cachedLookup{}, false
	}

	return item.Value(), true
}

// rememberLookup keeps a settled lookup: found with its path, or not found.
func (p *Proxy) rememberLookup(key string, lookup cachedLookup) {
	if p.lookups == nil {
		return
	}

	ttl := lookupNotFoundTTL
	if lookup.found {
		ttl = lookupFoundTTL
	}

	p.lookups.Set(key, lookup, ttl)
}
