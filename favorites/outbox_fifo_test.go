package favorites_test

import (
	"context"
	"encoding/json"
	f "github.com/StuHelper/stuhelper-services/favorites"
	"testing"
)

func TestPendingOutboxDeliversOldestEligibleEvents(t *testing.T) {
	x := setup(t)
	ctx := context.Background()
	for i, kind := range []string{"teacher", "course", "course"} {
		owner := []string{"first", "second", "third"}[i]
		key := "add"
		if _, err := x.s.Add(ctx, owner, key, f.Add{Kind: kind, TargetID: kind}); err != nil {
			t.Fatal(err)
		}
	}
	teacher := f.ActivityID("teacher", "teacher", x.s.Now())
	course := f.ActivityID("course", "course", x.s.Now())
	delivered := relayFavoritesOutbox(t, x.repo, 10)
	if len(delivered) != 3 {
		t.Fatalf("want 3 relayed events, got %d", len(delivered))
	}
	seenCourseRevs := []int64{}
	sawTeacher := false
	for _, ev := range delivered {
		var activity f.Activity
		if err := json.Unmarshal(ev.Data, &activity); err != nil {
			t.Fatal(err)
		}
		switch ev.Subject {
		case teacher:
			if activity.Revision != 1 {
				t.Fatalf("teacher rev=%d want 1", activity.Revision)
			}
			sawTeacher = true
		case course:
			seenCourseRevs = append(seenCourseRevs, activity.Revision)
		}
	}
	if !sawTeacher || len(seenCourseRevs) != 2 || seenCourseRevs[0] != 1 || seenCourseRevs[1] != 2 {
		t.Fatalf("unexpected delivery order: teacher=%v courseRevs=%v", sawTeacher, seenCourseRevs)
	}
}
