package moderation_test

import (
	"context"
	"errors"
	"testing"
	"time"

	m "github.com/StuHelper/stuhelper-services/moderation"
)

func TestCommunityModerationPoliciesAndSchoolQueue(t *testing.T) {
	s, _, _ := fixture(t)
	ctx := context.Background()
	admin := m.Principal{Subject: "admin"}
	for _, tc := range []struct{ kind, defaultMode string }{
		{"community_post", "published"},
		{"community_comment", "published"},
		{"boya_material", "published"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			mode, err := s.Check(ctx, "school", tc.kind, "合成标题", "合成内容")
			if err != nil || mode != tc.defaultMode {
				t.Fatalf("default = %q, %v", mode, err)
			}
			for i, mode := range []string{"published", "pending", "review"} {
				policy := m.Policy{SchoolID: "school", Kind: tc.kind, Mode: mode, Revision: int64(i), BlockedTerms: []string{"blocked sample"}}
				if err := s.SetPolicy(ctx, admin, mode, policy); err != nil {
					t.Fatal(err)
				}
				view, err := s.GetPolicy(ctx, admin, "school", tc.kind)
				if err != nil || view.Source != "school" || view.Effective.Mode != mode {
					t.Fatalf("configured policy = %+v, %v", view, err)
				}
				allowed, err := s.Check(ctx, "school", tc.kind, "合成标题", "合成内容")
				if err != nil || allowed != mode {
					t.Fatalf("effective school mode = %q, %v", allowed, err)
				}
				otherSchool, err := s.Check(ctx, "other-school", tc.kind, "合成标题", "合成内容")
				if err != nil || otherSchool != tc.defaultMode {
					t.Fatalf("a school override changed another school's default = %q, %v", otherSchool, err)
				}
			}
			preview, err := s.PreviewPolicy(ctx, admin, m.PolicyPreviewInput{SchoolID: "school", Kind: tc.kind, Body: "Blocked sample"})
			if err != nil || preview.EffectiveMode != "review" || preview.Result != "blocked" {
				t.Fatalf("preview = %+v, %v", preview, err)
			}
			object := m.Object{ID: tc.kind + "-synthetic", Kind: tc.kind, SchoolID: "school", Owner: "author", Revision: 1}
			tracked, err := s.Track(ctx, tc.kind+"-event", object)
			if err != nil || tracked.State != "waiting" || tracked.ContentKind != tc.kind {
				t.Fatalf("tracked = %+v, %v", tracked, err)
			}
			replay, err := s.Track(ctx, tc.kind+"-event", object)
			if err != nil || replay.ID != tracked.ID {
				t.Fatalf("replay = %+v, %v", replay, err)
			}
			filter := m.TaskFilter{School: "school", ContentKind: tc.kind, Admin: true, Limit: 10}
			rows, err := s.FilteredList(ctx, admin, filter)
			if err != nil || len(rows) != 1 || rows[0].ID != tracked.ID {
				t.Fatalf("school queue = %+v, %v", rows, err)
			}
			filter.School = "other-school"
			if _, err := s.FilteredList(ctx, admin, filter); !errors.Is(err, m.ErrForbidden) {
				t.Fatalf("cross-school queue: %v", err)
			}
			decision := m.Decide{Revision: tracked.Revision, Decision: m.Decision{Action: "publish", ObjectID: object.ID, Revision: object.Revision}}
			if _, err := s.Decide(ctx, m.Principal{Subject: "other-school-admin"}, tracked.ID, tc.kind+"-decision", decision); !errors.Is(err, m.ErrForbidden) {
				t.Fatalf("out-of-school decision: %v", err)
			}
			audits, err := s.Repo.(m.AuditReader).ReadAudit(ctx, m.AuditRequest{
				Principal: admin.Subject, Scopes: []m.AuditScope{{School: "school", Group: "*", Module: "moderation"}},
				Target: "task/" + tracked.ID, Action: "moderation.decision_denied.v1", Until: time.Now().Add(time.Minute), Limit: 10,
			})
			if err != nil || len(audits.Records) != 1 || audits.Records[0].Result != "denied" {
				t.Fatalf("school audit = %+v, %v", audits, err)
			}
		})
	}
	summary, err := s.QueueSummary(ctx, admin, "school")
	if err != nil || summary.ByContentKind.CommunityPost != 1 || summary.ByContentKind.CommunityComment != 1 || summary.ByContentKind.BoyaMaterial != 1 {
		t.Fatalf("school summary = %+v, %v", summary, err)
	}
}
