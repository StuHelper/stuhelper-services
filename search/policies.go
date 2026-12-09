package search

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/StuHelper/stuhelper-platform/cache"
	"github.com/StuHelper/stuhelper-platform/policy"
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
		s.popularCacheTTL = ttl
	}
	return s.popularCache
}

func (s *Service) invalidatePopularCache() {
	s.popularCacheMu.Lock()
	c := s.popularCache
	s.popularCacheMu.Unlock()
	if c != nil {
		c.InvalidateAll()
	}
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
