package informationquery_test

import (
	"context"
	"errors"
	"testing"

	"github.com/StuHelper/stuhelper-platform/admin"
	iq "github.com/StuHelper/stuhelper-services/informationquery"
)

func TestLiveSettingsRequireSiteAuthorizationAndConfiguredBot(t *testing.T) {
	ctx := context.Background()
	store := &settingsStore{}
	authority := &auth{caps: map[string]bool{"information-query.settings.manage": true}, scope: scope}
	service := iq.Service{
		Auth: authority, Settings: store,
		SettingsDefaults: iq.RuntimeSettings{RetentionMonths: 24, PrunePaused: true},
	}
	adminDelivery := iq.Delivery{Channel: "admin"}
	if _, err := service.ReadAdminSettings(ctx, actor, adminDelivery); !errors.Is(err, iq.ErrForbidden) {
		t.Fatal("school-scoped administrator managed site settings", err)
	}
	authority.scope = admin.Global
	out, err := service.ReadAdminSettings(ctx, actor, adminDelivery)
	if err != nil || out.Revision != "0" || out.RetentionMonths != 24 || !out.PrunePaused || out.BotConfigured {
		t.Fatal("lost configured defaults", err)
	}
	if _, err := service.ReadAdminSettings(ctx, actor, iq.Delivery{Channel: "bot_private"}); !errors.Is(err, iq.ErrForbidden) {
		t.Fatal("bot channel can read settings", err)
	}
	on, paused, months := true, false, 15
	request := iq.SettingsUpdate{ExpectedRevision: "0", BotEnabled: &on, RetentionMonths: &months, PrunePaused: &paused}
	if _, err := service.ReplaceAdminSettings(ctx, actor, "request", adminDelivery, "idem", request); !errors.Is(err, iq.ErrInvalid) || store.writes != 0 {
		t.Fatal("unconfigured bot enabled", err)
	}
	service.BotConfigured = true
	out, err = service.ReplaceAdminSettings(ctx, actor, "request", adminDelivery, "idem", request)
	if err != nil || out.Revision != "1" || out.PrunePaused || !out.BotEnabled || out.RetentionMonths != 15 ||
		store.audit.Actor != actor.Key() || store.audit.Action != "settings.update" || store.audit.CreatedAt.IsZero() {
		t.Fatal("setting change missing audit context", err)
	}
	enabled, err := service.BotEnabledNow(ctx)
	if !enabled || err != nil {
		t.Fatal("bot startup setting overrides the persisted setting", err)
	}
	store.err = iq.ErrUnavailable
	enabled, err = service.BotEnabledNow(ctx)
	if enabled || !errors.Is(err, iq.ErrUnavailable) {
		t.Fatal("settings storage fault opened bot access", err)
	}
}

type settingsStore struct {
	value  iq.RuntimeSettings
	audit  iq.Audit
	writes int
	err    error
}

func (s *settingsStore) ReadSettings(context.Context) (iq.RuntimeSettings, bool, error) {
	return s.value, s.writes > 0, s.err
}

func (s *settingsStore) ReplaceSettings(_ context.Context, value iq.RuntimeSettings, _ int64, _ string, audit iq.Audit) (iq.RuntimeSettings, error) {
	s.writes++
	value.Revision = "1"
	s.value, s.audit = value, audit
	return value, nil
}
