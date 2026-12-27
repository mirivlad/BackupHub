package domain

import (
	"testing"
	"time"
)

func TestRetentionProtectsHoldAndLastVerified(t *testing.T) {
	now := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	points := []Point{
		{ID: "new-broken", At: now.Add(-time.Hour)},
		{ID: "last-good", At: now.Add(-24 * time.Hour), Verified: true},
		{ID: "held", At: now.Add(-48 * time.Hour), Held: true},
		{ID: "old", At: now.Add(-72 * time.Hour)},
	}
	result, err := PlanRetention(points, RetentionPolicy{KeepLast: 1}, now)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, id := range result.Keep {
		got[id] = true
	}
	if !got["last-good"] || !got["held"] || !got["new-broken"] {
		t.Fatalf("lost protected snapshots: %+v", result)
	}
	if len(result.Delete) != 1 || result.Delete[0] != "old" {
		t.Fatalf("unexpected deletion: %+v", result)
	}
}
func TestRetentionRejectsDuplicate(t *testing.T) {
	now := time.Now().UTC()
	_, err := PlanRetention([]Point{{ID: "x", At: now}, {ID: "x", At: now}}, RetentionPolicy{}, now)
	if err == nil {
		t.Fatal("duplicate accepted")
	}
}

func TestRetentionRetainAllKeepsEverything(t *testing.T) {
	now := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	points := []Point{
		{ID: "a", At: now.Add(-time.Hour), Verified: true},
		{ID: "b", At: now.Add(-72 * time.Hour), Verified: true},
		{ID: "c", At: now.Add(-1000 * time.Hour)},
	}
	plan, err := PlanRetention(points, RetentionPolicy{RetainAll: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Delete) != 0 || len(plan.Keep) != 3 {
		t.Fatalf("retain-all deleted data: %+v", plan)
	}
}

func TestRetentionCalendarBucketsUseTimezoneAndYearly(t *testing.T) {
	// 2026-01-01 00:30 UTC is still 2025-12-31 in Los Angeles.
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	points := []Point{
		{ID: "new", At: time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC), Verified: true},
		{ID: "local-old-year", At: time.Date(2026, 1, 1, 0, 30, 0, 0, time.UTC), Verified: true},
	}
	plan, err := PlanRetention(points, RetentionPolicy{
		KeepLast: 1, YearlyYears: 1, Timezone: "America/Los_Angeles",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Keep) != 1 || plan.Keep[0] != "new" || len(plan.Delete) != 1 || plan.Delete[0] != "local-old-year" {
		t.Fatalf("timezone boundary did not select local year: %+v", plan)
	}
	yearPoints := []Point{
		{ID: "new", At: time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC), Verified: true},
		{ID: "prev-year", At: time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC), Verified: true},
		{ID: "old", At: time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC), Verified: true},
		{ID: "broken-old", At: time.Date(2025, 6, 1, 0, 1, 0, 0, time.UTC)},
	}
	plan, err = PlanRetention(yearPoints, RetentionPolicy{KeepLast: 1, YearlyYears: 2}, now)
	if err != nil {
		t.Fatal(err)
	}
	keep := map[string]bool{}
	for _, id := range plan.Keep {
		keep[id] = true
	}
	for _, id := range []string{"new", "prev-year"} {
		if !keep[id] {
			t.Fatalf("yearly bucket lost %s: %+v", id, plan)
		}
	}
	// Unverified points do not occupy calendar slots and are not force-kept
	// unless they are the newest or explicitly held.
	if keep["broken-old"] || keep["old"] {
		t.Fatalf("unexpected old snapshot retained: %+v", plan)
	}
}
