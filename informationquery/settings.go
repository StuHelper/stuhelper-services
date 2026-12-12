package informationquery

import (
	"context"
	"errors"
	"math"
	"strconv"
	"time"

	"github.com/StuHelper/stuhelper-platform/account"
	"github.com/StuHelper/stuhelper-platform/admin"
)

type RuntimeSettings struct {
	Revision        string `json:"revision"`
	BotEnabled      bool   `json:"bot_enabled"`
	RetentionMonths int    `json:"retention_months"`
	PrunePaused     bool   `json:"prune_paused"`
	BotConfigured   bool   `json:"bot_configured"`
}

type SettingsUpdate struct {
	ExpectedRevision string `json:"expected_revision"`
	BotEnabled       *bool  `json:"bot_enabled"`
	RetentionMonths  *int   `json:"retention_months"`
	PrunePaused      *bool  `json:"prune_paused"`
}

type SettingsRepository interface {
	ReadSettings(context.Context) (RuntimeSettings, bool, error)
	ReplaceSettings(context.Context, RuntimeSettings, int64, string, Audit) (RuntimeSettings, error)
}

// SettingsCapability is the site-wide permission to read and update query settings.
const SettingsCapability = "information-query.settings.manage"

var settingsScope = admin.Scope{School: "*", Group: "*", Module: "information-query"}

func parseSettingsRevision(value string) (int64, bool) {
	n, err := strconv.ParseInt(value, 10, 64)
	return n, err == nil && n >= 0 && strconv.FormatInt(n, 10) == value
}

func (s Service) RuntimeSettings(ctx context.Context) (RuntimeSettings, error) {
	if s.Settings != nil {
		settings, found, err := s.Settings.ReadSettings(ctx)
		if err != nil {
			return RuntimeSettings{}, ErrUnavailable
		}
		if found {
			settings.BotConfigured = s.BotConfigured
			return settings, nil
		}
	}
	defaults := s.SettingsDefaults
	defaults.Revision = "0"
	defaults.BotEnabled = defaults.BotEnabled || s.BotEnabled
	defaults.BotConfigured = s.BotConfigured
	if defaults.RetentionMonths == 0 {
		defaults.RetentionMonths = 12
	}
	if defaults.RetentionMonths < 12 || defaults.RetentionMonths > 120 {
		return RuntimeSettings{}, ErrUnavailable
	}
	return defaults, nil
}

// BotEnabledNow reads the setting for the current request and fails closed if
// persisted settings or the host's bot configuration are unavailable.
func (s Service) BotEnabledNow(ctx context.Context) (bool, error) {
	settings, err := s.RuntimeSettings(ctx)
	if err != nil {
		return false, err
	}
	return settings.BotEnabled && (s.Settings == nil || settings.BotConfigured), nil
}

func (s Service) authorizeSettings(ctx context.Context, p account.Principal, d Delivery) error {
	if !p.Valid() {
		return ErrUnauthenticated
	}
	if d != (Delivery{Channel: "admin"}) {
		return ErrForbidden
	}
	allowed, err := s.checkCapability(ctx, p, SettingsCapability, settingsScope)
	if err != nil {
		return err
	}
	if !allowed {
		return ErrForbidden
	}
	if s.Settings == nil {
		return ErrUnavailable
	}
	return nil
}

func (s Service) ReadAdminSettings(ctx context.Context, p account.Principal, d Delivery) (RuntimeSettings, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := s.authorizeSettings(ctx, p, d); err != nil {
		return RuntimeSettings{}, err
	}
	return s.RuntimeSettings(ctx)
}

func (s Service) ReplaceAdminSettings(ctx context.Context, p account.Principal, requestID string, d Delivery, idempotencyKey string, input SettingsUpdate) (RuntimeSettings, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := s.authorizeSettings(ctx, p, d); err != nil {
		return RuntimeSettings{}, err
	}
	expected, ok := parseSettingsRevision(input.ExpectedRevision)
	if !ok || expected == math.MaxInt64 || !clean(requestID, 128) || !clean(idempotencyKey, 128) ||
		input.BotEnabled == nil || input.RetentionMonths == nil || input.PrunePaused == nil ||
		*input.RetentionMonths < 12 || *input.RetentionMonths > 120 {
		return RuntimeSettings{}, ErrInvalid
	}
	if *input.BotEnabled && !s.BotConfigured {
		return RuntimeSettings{}, detailErr(ErrInvalid, "bot_not_configured", "", "")
	}
	pending := RuntimeSettings{BotEnabled: *input.BotEnabled, RetentionMonths: *input.RetentionMonths, PrunePaused: *input.PrunePaused}
	event := s.start(p, requestID, "settings.update", settingsScope, d)
	event.Revision = strconv.FormatInt(expected+1, 10)
	event.Targets = []string{"information-query.settings"}
	event.Basis = []string{SettingsCapability}
	event.Count = 1
	event.Result = "success"
	next, err := s.Settings.ReplaceSettings(ctx, pending, expected, idempotencyKey, event)
	if err != nil && !errors.Is(err, ErrConflict) {
		return RuntimeSettings{}, ErrUnavailable
	}
	next.BotConfigured = s.BotConfigured
	return next, err
}
