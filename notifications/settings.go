package notifications

import (
	"context"
	"errors"
	"regexp"
	"time"
)

const SettingsCapability = "notifications.configure"

var (
	ErrSettingsRevision = errors.New("settings_revision_conflict")
	settingsRequestKey  = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)
)

// Settings is the currently effective site-wide notification policy.
type Settings struct {
	Revision               int64 `json:"revision"`
	ReadRetentionSeconds   int   `json:"read_retention_seconds"`
	UnreadRetentionSeconds int   `json:"unread_retention_seconds"`
	AggregationSeconds     int   `json:"aggregation_seconds"`
}

func (s Settings) valid() bool {
	return s.Revision > 0 &&
		s.ReadRetentionSeconds >= 1 && s.ReadRetentionSeconds <= int(DefaultReadRetention/time.Second) &&
		s.UnreadRetentionSeconds >= 1 && s.UnreadRetentionSeconds <= int(DefaultUnreadRetention/time.Second) &&
		s.AggregationSeconds >= 1 && s.AggregationSeconds <= s.UnreadRetentionSeconds
}

type SettingsRepository interface {
	InitializeSettings(context.Context, Settings) error
	Settings(context.Context) (Settings, error)
	UpdateSettings(context.Context, string, string, Settings) (Settings, error)
}

func (s *Service) InitializeSettings(ctx context.Context) error {
	repo, ok := s.repo.(SettingsRepository)
	if !ok {
		return ErrUnavailable
	}
	initial := Settings{Revision: 1,
		ReadRetentionSeconds:   int(s.config.ReadRetention / time.Second),
		UnreadRetentionSeconds: int(s.config.UnreadRetention / time.Second),
		AggregationSeconds:     int(s.config.AggregationWindow / time.Second),
	}
	if !initial.valid() {
		return ErrInput
	}
	return repo.InitializeSettings(ctx, initial)
}

func (s *Service) Settings(ctx context.Context) (Settings, error) {
	repo, ok := s.repo.(SettingsRepository)
	if !ok {
		return Settings{}, ErrUnavailable
	}
	setting, err := repo.Settings(ctx)
	if errors.Is(err, ErrNotFound) || (err == nil && !setting.valid()) {
		return Settings{}, ErrUnavailable
	}
	return setting, err
}

func (s *Service) UpdateSettings(ctx context.Context, actor, key string, setting Settings) (Settings, error) {
	repo, ok := s.repo.(SettingsRepository)
	if !ok {
		return Settings{}, ErrUnavailable
	}
	if !valid(actor, 2048) || !settingsRequestKey.MatchString(key) || !setting.valid() {
		return Settings{}, ErrInput
	}
	return repo.UpdateSettings(ctx, actor, key, setting)
}

type notificationDurations struct {
	read, unread, aggregation time.Duration
}

func (window notificationDurations) cutoffs(now time.Time) RetentionCutoffs {
	return RetentionCutoffs{Read: now.Add(-window.read), Unread: now.Add(-window.unread)}
}

func (s *Service) durations(ctx context.Context) (notificationDurations, error) {
	if repo, ok := s.repo.(SettingsRepository); ok {
		setting, err := repo.Settings(ctx)
		if err == nil {
			if !setting.valid() {
				return notificationDurations{}, ErrUnavailable
			}
			return notificationDurations{
				read:        time.Duration(setting.ReadRetentionSeconds) * time.Second,
				unread:      time.Duration(setting.UnreadRetentionSeconds) * time.Second,
				aggregation: time.Duration(setting.AggregationSeconds) * time.Second,
			}, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return notificationDurations{}, err
		}
	}
	// Library callers without a settings repository or host bootstrap still use
	// their configured limits. The production host seeds the shared revision.
	return notificationDurations{read: s.config.ReadRetention, unread: s.config.UnreadRetention, aggregation: s.config.AggregationWindow}, nil
}

func (s *Service) retentionTime(window notificationDurations) func() (time.Time, RetentionCutoffs) {
	return func() (time.Time, RetentionCutoffs) {
		now := s.now().UTC()
		return now, window.cutoffs(now)
	}
}

// SettingsAuditFilter is an internal query over site-wide notification
// settings changes. The host supplies its already-authorized filters.
type SettingsAuditFilter struct {
	Snapshot string
	Actor    string
	From     time.Time
	Until    time.Time
	Before   *SettingsAuditPosition
	Limit    int
}

type SettingsAuditPosition struct {
	Time           time.Time
	BeforeRevision int64
}

type SettingsAuditBatch struct {
	Snapshot string
	Records  []SettingsAuditRecord
}

type SettingsAuditRecord struct {
	Revision int64
	Actor    string
	Time     time.Time
}
