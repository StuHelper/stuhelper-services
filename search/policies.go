package search

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

// PopularEncoded serves GET /api/v1/search/popular through the L3 ReadThroughCache
// after executing live per-viewer authorization so revoked items never leak while
// repeated conditional requests skip re-encoding and ranking work.
func (s *Service) PopularEncoded(ctx context.Context, user string, params PopularParams) (transport.EncodedPayload, error) {
	ttl, err := s.popularCacheTTLDuration(ctx)
	if err != nil {
		return transport.EncodedPayload{}, err
	}
	page, err := s.PopularWithParams(ctx, user, params)
	if err != nil {
		return transport.EncodedPayload{}, err
	}
	h := sha256.New()
	_, _ = h.Write([]byte(strconv.Itoa(page.WindowDays)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(page.NextCursor))
	for _, it := range page.Items {
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(it.Target.Source))
		_, _ = h.Write([]byte{1})
		_, _ = h.Write([]byte(it.Target.Kind))
		_, _ = h.Write([]byte{1})
		_, _ = h.Write([]byte(it.Target.ID))
		_, _ = h.Write([]byte{1})
		_, _ = h.Write([]byte(it.Title))
		_, _ = h.Write([]byte{1})
		_, _ = h.Write([]byte(it.SchoolID))
		_, _ = h.Write([]byte{1})
		_, _ = h.Write([]byte(it.Code))
		_, _ = h.Write([]byte{1})
		_, _ = h.Write([]byte(it.EnglishName))
		_, _ = h.Write([]byte{1})
		_, _ = h.Write([]byte(it.CourseID))
		if it.At != nil {
			_, _ = h.Write([]byte{1})
			_, _ = h.Write([]byte(strconv.FormatInt(it.At.UnixNano(), 10)))
		}
	}
	sig := hex.EncodeToString(h.Sum(nil)[:16])
	return s.popularEncodedCache(ttl).Get(ctx, sig, func(context.Context) (transport.EncodedPayload, error) {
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
