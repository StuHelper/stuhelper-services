package moderation_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/StuHelper/stuhelper-platform/transport"
	m "github.com/StuHelper/stuhelper-services/moderation"
	f "github.com/StuHelper/stuhelper-services/moderation/feedback"
	"github.com/StuHelper/stuhelper-services/moderation/httpapi"
	pg "github.com/StuHelper/stuhelper-services/moderation/postgres"
)

func TestModerationConditionalReadsAndPrivateEvidence(t *testing.T) {
	repo, _ := database(t)
	teacher := &teacherComplaintContent{id: "teacher", revision: 1, visible: true}
	s := &m.Service{Repo: repo, Access: globalHealthAccess{}, Content: &content{revision: 1}, TeacherHomepageContent: teacher}
	inbox := &f.Service{Repo: &pg.FeedbackRepository{Pool: repo.Pool}, Access: &feedbackAccess{}, Blobs: &feedbackBlobs{values: map[string][]byte{}}}
	h := httpapi.Handler{Service: s, Feedback: inbox, Authenticate: func(req *http.Request) (m.Principal, error) {
		return m.Principal{Subject: req.Header.Get("Test-Principal")}, nil
	}}.Routes()
	read := func(path, actor, tag string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/moderation/"+path, nil)
		r.Header.Set("Test-Principal", actor)
		r.Header.Set("If-None-Match", tag)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	tags := map[string]string{}
	for _, path := range []string{"health", "policies?school_id=school&kind=course", "tasks/summary?school_id=school", "teacher-homepage-complaints/teacher/target"} {
		first := read(path, "platform-admin", "")
		tag := first.Header().Get("ETag")
		if first.Code != 200 || tag == "" || first.Header().Get("Cache-Control") != "private, no-cache" {
			t.Fatal(path, first.Code, first.Header(), first.Body)
		}
		if hit := read(path, "platform-admin", tag); hit.Code != 304 || hit.Body.Len() != 0 || hit.Header().Get("ETag") != tag {
			t.Fatal(path, hit.Code, hit.Header(), hit.Body)
		}
		tags[path] = tag
	}
	ctx := t.Context()
	teacher.revision++
	if err := s.SetPolicy(ctx, m.Principal{Subject: "admin"}, "policy", m.Policy{SchoolID: "school", Kind: "course", Mode: "pending", BlockedTerms: []string{}}); err != nil {
		t.Fatal(err)
	}
	task, err := s.Submit(ctx, m.Principal{Subject: "student"}, "report", m.Submission{
		ObjectID: "review", Kind: "report", Reason: "report", Evidence: []string{"private evidence"},
	})
	if err != nil {
		t.Fatal(err)
	}
	mail, err := inbox.Ingest(ctx, feedbackInput("feedback"))
	if err != nil {
		t.Fatal(err)
	}
	for path, tag := range tags {
		next := read(path, "platform-admin", tag)
		if next.Code != 200 || next.Header().Get("ETag") == "" || next.Header().Get("ETag") == tag {
			t.Fatal(path, next.Code, next.Header(), next.Body)
		}
		denied := read(path, "student", next.Header().Get("ETag"))
		var problem transport.ProblemDetails
		if err := json.Unmarshal(denied.Body.Bytes(), &problem); err != nil || denied.Code != 403 || problem.Status != 403 ||
			problem.Code != "forbidden" || problem.RequestID == "" || denied.Header().Get("Content-Type") != "application/problem+json" ||
			denied.Header().Get("ETag") != "" || denied.Header().Get("Cache-Control") != "no-store" {
			t.Fatal(path, err, denied.Code, denied.Header(), denied.Body)
		}
	}
	for path, actor := range map[string]string{
		"tasks": "student", "tasks/page": "student", "tasks/" + task.ID: "student",
		"feedback": "operator", "feedback/" + mail.ID: "operator", "feedback/" + mail.ID + "/attachments/one": "operator",
	} {
		private := read(path, actor, "*")
		if private.Code != 200 || private.Header().Get("Cache-Control") != "no-store" || private.Header().Get("ETag") != "" {
			t.Fatal(path, private.Code, private.Header(), private.Body)
		}
	}
	denied := read("feedback", "student", "*")
	if denied.Code != 403 || denied.Header().Get("Content-Type") != "application/problem+json" || denied.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(denied.Code, denied.Header(), denied.Body)
	}
}
