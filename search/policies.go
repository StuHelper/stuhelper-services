package search

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"hash"
	"strconv"
	"time"

	"github.com/StuHelper/stuhelper-platform/cache"
	"github.com/StuHelper/stuhelper-platform/policy"
	"github.com/StuHelper/stuhelper-platform/transport"
	"github.com/StuHelper/stuhelper-services/search/internal/activityday"
)

const (
	PolicyPopularCacheTTLSeconds = "search.popular_cache_ttl_seconds"

	defaultPopularCacheTTLSeconds = 300
	minPopularCacheTTLSeconds     = 30
	maxPopularCacheTTLSeconds     = 3600
	popularCacheMaxEntries        = 512
)

// PolicyDescriptors returns the dynamic search policies managed through the
// platform policy center.
func PolicyDescriptors() []policy.Descriptor {
	minTTL := int64(minPopularCacheTTLSeconds)
	maxTTL := int64(maxPopularCacheTTLSeconds)
	return []policy.Descriptor{
		{
			Key:            PolicyPopularCacheTTLSeconds,
			Module:         "search",
			Scope:          policy.Global,
			ValueType:      policy.DurationSeconds,
			Unit:           "seconds",
			Default:        json.RawMessage(strconv.Itoa(defaultPopularCacheTTLSeconds)),
			Min:            &minTTL,
			Max:            &maxTTL,
			TitleKey:       "policy.search.popular_cache_ttl_seconds.title",
			DescriptionKey: "policy.search.popular_cache_ttl_seconds.description",
		},
	}
}

type popularCacheKey struct {
	User           string
	Kind           string
	Day            string
	WindowDays     int
	MinimumSamples int
	Weights        [4]float64
}

func (s *Service) popularCacheTTLDuration(ctx context.Context) (time.Duration, error) {
	if s.config.Policies == nil {
		return 0, nil
	}
	secs, err := (policy.Getter[int]{Store: s.config.Policies, Key: PolicyPopularCacheTTLSeconds}).Get(ctx, "")
	if err != nil || secs < minPopularCacheTTLSeconds || secs > maxPopularCacheTTLSeconds {
		return 0, ErrUnavailable
	}
	return time.Duration(secs) * time.Second, nil
}

func (s *Service) popularRankingCache(ttl time.Duration) *cache.ReadThroughCache[popularCacheKey, []Target] {
	s.popularCacheMu.Lock()
	defer s.popularCacheMu.Unlock()
	if s.popularCache == nil || s.popularCacheTTL != ttl {
		s.popularCache = cache.New[popularCacheKey, []Target](popularCacheMaxEntries, ttl, s.config.Now)
		s.popularPayloadCache = cache.New[string, transport.EncodedPayload](popularCacheMaxEntries, ttl, s.config.Now)
		s.popularCacheTTL = ttl
	}
	return s.popularCache
}

func (s *Service) popularEncodedCache(ttl time.Duration) *cache.ReadThroughCache[string, transport.EncodedPayload] {
	if ttl <= 0 {
		ttl = 15 * time.Second
	}
	s.popularCacheMu.Lock()
	defer s.popularCacheMu.Unlock()
	if s.popularPayloadCache == nil || s.popularCacheTTL != ttl {
		s.popularCache = cache.New[popularCacheKey, []Target](popularCacheMaxEntries, ttl, s.config.Now)
		s.popularPayloadCache = cache.New[string, transport.EncodedPayload](popularCacheMaxEntries, ttl, s.config.Now)
		s.popularCacheTTL = ttl
	}
	return s.popularPayloadCache
}

func (s *Service) invalidatePopularCache() {
	s.popularCacheMu.Lock()
	c := s.popularCache
	pc := s.popularPayloadCache
	s.popularCacheMu.Unlock()
	if c != nil {
		c.InvalidateAll()
	}
	if pc != nil {
		pc.InvalidateAll()
	}
}

type indexRevisionReader interface {
	IndexRevision(context.Context) (string, bool, error)
}

// IndexRevision returns a lightweight index revision token for conditional HTTP 304 checks.
func (s *Service) IndexRevision(ctx context.Context) (string, bool, error) {
	reader, ok := s.repo.(indexRevisionReader)
	if !ok {
		return "", false, nil
	}
	return reader.IndexRevision(ctx)
}

func writeLenPrefixedField(h hash.Hash, s string) {
	_, _ = h.Write([]byte(strconv.Itoa(len(s))))
	_, _ = h.Write([]byte{':'})
	_, _ = h.Write([]byte(s))
	_, _ = h.Write([]byte{';'})
}

func writeLenPrefixedSlice(h hash.Hash, values []string) {
	_, _ = h.Write([]byte(strconv.Itoa(len(values))))
	_, _ = h.Write([]byte{'['})
	for _, v := range values {
		writeLenPrefixedField(h, v)
	}
	_, _ = h.Write([]byte{']'})
}

func writePopularItemDigest(h hash.Hash, it Item) {
	writeLenPrefixedField(h, it.Target.Source)
	writeLenPrefixedField(h, it.Target.Kind)
	writeLenPrefixedField(h, it.Target.ID)
	writeLenPrefixedField(h, it.Title)
	writeLenPrefixedField(h, it.SchoolID)
	writeLenPrefixedField(h, it.Code)
	writeLenPrefixedField(h, it.EnglishName)
	writeLenPrefixedField(h, it.CourseID)
	writeLenPrefixedSlice(h, it.FormerCodes)
	writeLenPrefixedSlice(h, it.FormerNames)
	writeLenPrefixedSlice(h, it.TeacherIDs)
	if it.At != nil {
		writeLenPrefixedField(h, "1:"+strconv.FormatInt(it.At.UTC().UnixNano(), 10))
	} else {
		writeLenPrefixedField(h, "0")
	}
}

// SearchEncoded runs SearchWithParams (including live per-viewer source
// authorization and revocation checks) and returns a pre-encoded conditional
// payload whose ETag digest reflects the live-filtered result set.
func (s *Service) SearchEncoded(ctx context.Context, user string, params SearchParams) (transport.EncodedPayload, error) {
	page, err := s.SearchWithParams(ctx, user, params)
	if err != nil {
		return transport.EncodedPayload{}, err
	}
	h := sha256.New()
	writeLenPrefixedField(h, page.NextCursor)
	_, _ = h.Write([]byte(strconv.Itoa(len(page.Items))))
	_, _ = h.Write([]byte{'['})
	for _, it := range page.Items {
		writePopularItemDigest(h, it)
	}
	_, _ = h.Write([]byte{']'})
	sig := hex.EncodeToString(h.Sum(nil))
	return transport.EncodeJSONPayload("srch:"+sig, page)
}

// PopularEncoded serves GET /api/v1/search/popular through the L3 ReadThroughCache
// after executing live per-viewer authorization so revoked items never leak while
// repeated conditional requests skip ranking persistence, cursor sealing, and JSON encoding.
func (s *Service) PopularEncoded(ctx context.Context, user string, params PopularParams) (transport.EncodedPayload, error) {
	ttl, err := s.popularCacheTTLDuration(ctx)
	if err != nil {
		return transport.EncodedPayload{}, err
	}
	resolved, err := s.resolvePopularPage(ctx, user, params)
	if err != nil {
		return transport.EncodedPayload{}, err
	}
	h := sha256.New()
	writeLenPrefixedField(h, user)
	writeLenPrefixedField(h, resolved.scope)
	writeLenPrefixedField(h, strconv.Itoa(resolved.windowDays))
	writeLenPrefixedField(h, resolved.snapshot)
	writeLenPrefixedField(h, strconv.Itoa(resolved.offset))
	if resolved.offset < len(resolved.targets) {
		writeLenPrefixedField(h, "more")
		// Include tail targets so ranking changes beyond the first page rotate the cached snapshot cursor.
		_, _ = h.Write([]byte(strconv.Itoa(len(resolved.targets) - resolved.offset)))
		_, _ = h.Write([]byte{'('})
		for _, t := range resolved.targets[resolved.offset:] {
			writeLenPrefixedField(h, t.Source)
			writeLenPrefixedField(h, t.Kind)
			writeLenPrefixedField(h, t.ID)
		}
		_, _ = h.Write([]byte{')'})
	} else {
		writeLenPrefixedField(h, "end")
	}
	_, _ = h.Write([]byte(strconv.Itoa(len(resolved.items))))
	_, _ = h.Write([]byte{'{'})
	for _, it := range resolved.items {
		writePopularItemDigest(h, it)
	}
	_, _ = h.Write([]byte{'}'})
	sig := hex.EncodeToString(h.Sum(nil)[:16])
	return s.popularEncodedCache(ttl).Get(ctx, sig, func(loadCtx context.Context) (transport.EncodedPayload, error) {
		page, err := s.finalizePopularPage(loadCtx, user, resolved)
		if err != nil {
			return transport.EncodedPayload{}, err
		}
		payload, err := transport.EncodeJSONPayload(sig, page)
		if err != nil {
			return transport.EncodedPayload{}, ErrUnavailable
		}
		return payload, nil
	})
}

func (s *Service) cachedRankedTargets(ctx context.Context, user, kind string, now time.Time, rp RankingPolicy) ([]Target, error) {
	ttl, err := s.popularCacheTTLDuration(ctx)
	if err != nil {
		return nil, err
	}
	if ttl <= 0 {
		return s.rankedTargets(ctx, user, kind, now, rp)
	}
	key := popularCacheKey{
		User:           user,
		Kind:           kind,
		Day:            activityday.Date(now),
		WindowDays:     rp.WindowDays,
		MinimumSamples: rp.MinimumSamples,
		Weights:        rp.Weights,
	}
	return s.popularRankingCache(ttl).Get(ctx, key, func(flightCtx context.Context) ([]Target, error) {
		timeout := s.config.QueryTimeout
		if timeout <= 0 {
			timeout = 5 * time.Second
		}
		loadCtx, cancel := context.WithTimeout(flightCtx, timeout)
		defer cancel()
		return s.rankedTargets(loadCtx, user, kind, now, rp)
	})
}
