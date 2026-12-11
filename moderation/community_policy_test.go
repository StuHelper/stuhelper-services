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

type communityObjectContent struct {
	m.Content
	obj *m.Object
}

func (c *communityObjectContent) Inspect(ctx context.Context, p m.Principal, id string) (m.Object, error) {
	if c.obj != nil && id == c.obj.ID {
		return *c.obj, nil
	}
	return c.Content.Inspect(ctx, p, id)
}

type communityTwoAdminAccess struct{}

func (communityTwoAdminAccess) Authorize(_ context.Context, p m.Principal, action, school string) error {
	if action == "submit" || action == "report" {
		return nil
	}
	if (p.Subject == "admin" || p.Subject == "reviewer") && school == "school" {
		return nil
	}
	return m.ErrForbidden
}

func TestCommunityModerationSubmissionAndDecisionRestrictions(t *testing.T) {
	s, _, _ := fixture(t)
	s.Access = communityTwoAdminAccess{}
	ctx := context.Background()
	admin := m.Principal{Subject: "admin"}
	author := m.Principal{Subject: "author"}
	reporter := m.Principal{Subject: "reporter"}

	obj := m.Object{ID: "community:p-restrict", Kind: "community_post", SchoolID: "school", Owner: "author", Revision: 1, Visible: true}
	s.Content = &communityObjectContent{Content: s.Content, obj: &obj}

	for _, kind := range []string{"edit_request", "delete_request"} {
		in := m.Submission{Kind: kind, ObjectID: obj.ID, Reason: "synthetic"}
		if kind == "edit_request" {
			in.ProposedBody = "updated"
		}
		if _, err := s.Submit(ctx, author, "k-"+kind, in); !errors.Is(err, m.ErrInput) {
			t.Fatalf("Submit(%s) on community_post = %v, want ErrInput", kind, err)
		}
	}

	report, err := s.Submit(ctx, reporter, "k-report", m.Submission{Kind: "report", ObjectID: obj.ID, Reason: "synthetic report", Category: "spam"})
	if err != nil {
		t.Fatalf("Submit(report): %v", err)
	}
	for _, badAction := range []string{"publish", "restore", "feature", "unfeature"} {
		d := m.Decide{Revision: report.Revision, Decision: m.Decision{Action: badAction, ObjectID: obj.ID, Revision: obj.Revision}}
		if _, err := s.Decide(ctx, admin, report.ID, "d-rep-"+badAction, d); !errors.Is(err, m.ErrInput) {
			t.Fatalf("Decide(report, %s) = %v, want ErrInput", badAction, err)
		}
	}
	decidedReport, err := s.Decide(ctx, admin, report.ID, "d-rep-hide", m.Decide{
		Revision: report.Revision,
		Decision: m.Decision{Action: "hide", ObjectID: obj.ID, Revision: obj.Revision, Reason: "hidden"},
	})
	if err != nil {
		t.Fatalf("Decide(report, hide): %v", err)
	}
	if _, err := s.Work(ctx, 10); err != nil {
		t.Fatalf("Work(report): %v", err)
	}
	obj.Visible = false
	obj.Revision = 2

	appeal, err := s.Submit(ctx, author, "k-appeal", m.Submission{
		Kind: "appeal", ObjectID: obj.ID, PreviousTaskID: decidedReport.ID, Reason: "please review again",
	})
	if err != nil {
		t.Fatalf("Submit(appeal): %v", err)
	}
	reviewer := m.Principal{Subject: "reviewer"}
	for _, badAction := range []string{"publish", "hide", "delete", "feature"} {
		d := m.Decide{Revision: appeal.Revision, Decision: m.Decision{Action: badAction, ObjectID: obj.ID, Revision: obj.Revision}}
		if _, err := s.Decide(ctx, reviewer, appeal.ID, "d-app-"+badAction, d); !errors.Is(err, m.ErrInput) {
			t.Fatalf("Decide(appeal, %s) = %v, want ErrInput", badAction, err)
		}
	}
	if _, err := s.Decide(ctx, reviewer, appeal.ID, "d-app-restore", m.Decide{
		Revision: appeal.Revision,
		Decision: m.Decision{Action: "restore", ObjectID: obj.ID, Revision: obj.Revision, Reason: "restored"},
	}); err != nil {
		t.Fatalf("Decide(appeal, restore): %v", err)
	}
}
