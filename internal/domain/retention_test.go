package domain

import (
	"fmt"
	"testing"
	"time"
)

func keepSet(plan RetentionPlan) map[string]bool {
	got := map[string]bool{}
	for _, id := range plan.Keep {
		got[id] = true
	}
	return got
}

func hasRule(plan RetentionPlan, id, kind string) bool {
	for _, rule := range plan.Rules[id] {
		if rule.Kind == kind {
			return true
		}
	}
	return false
}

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
	got := keepSet(result)
	if !got["last-good"] || !got["held"] || !got["new-broken"] {
		t.Fatalf("lost protected snapshots: %+v", result)
	}
	if len(result.Delete) != 1 || result.Delete[0] != "old" {
		t.Fatalf("unexpected deletion: %+v", result)
	}
	if !hasRule(result, "last-good", RuleCurrent) || !hasRule(result, "held", RuleHeld) || !hasRule(result, "new-broken", RuleNewest) {
		t.Fatalf("missing concrete rule matches: %+v", result.Rules)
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
	for _, id := range []string{"a", "b", "c"} {
		if !hasRule(plan, id, RuleRetainAll) {
			t.Fatalf("retain-all reason missing for %s: %+v", id, plan.Rules)
		}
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
		YearlyYears: 1, Timezone: "America/Los_Angeles",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	keep := keepSet(plan)
	if !keep["new"] || !keep["local-old-year"] || len(plan.Delete) != 0 {
		t.Fatalf("timezone boundary did not select previous local year: %+v", plan)
	}
	if !hasRule(plan, "local-old-year", RuleYearly) {
		t.Fatalf("yearly reason missing: %+v", plan.Rules)
	}
	yearPoints := []Point{
		{ID: "new", At: time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC), Verified: true},
		{ID: "prev-year", At: time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC), Verified: true},
		{ID: "old", At: time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC), Verified: true},
		{ID: "too-old", At: time.Date(2023, 6, 1, 0, 0, 0, 0, time.UTC), Verified: true},
		{ID: "broken-old", At: time.Date(2025, 6, 1, 0, 1, 0, 0, time.UTC)},
	}
	plan, err = PlanRetention(yearPoints, RetentionPolicy{YearlyYears: 2}, now)
	if err != nil {
		t.Fatal(err)
	}
	keep = keepSet(plan)
	for _, id := range []string{"new", "prev-year", "old"} {
		if !keep[id] {
			t.Fatalf("yearly bucket lost %s: %+v", id, plan)
		}
	}
	// Unverified points do not occupy calendar slots and do not get selected;
	// points outside the previous-year window are not used to fill gaps.
	if keep["broken-old"] || keep["too-old"] {
		t.Fatalf("unexpected old snapshot retained: %+v", plan)
	}
}

func TestRetentionIrkutskExampleAndAdditionalLast(t *testing.T) {
	location, err := time.LoadLocation("Asia/Irkutsk")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, location)
	points := []Point{}
	for _, day := range []int{28, 25, 24, 21, 18, 16, 14, 11} {
		points = append(points, Point{ID: fmt.Sprintf("dec-%02d", day), At: time.Date(2026, 12, day, 12, 0, 0, 0, location), Verified: true})
	}

	plan, err := PlanRetention(points, RetentionPolicy{WeeklyWeeks: 2, Timezone: "Asia/Irkutsk"}, now)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"dec-28": true, "dec-25": true, "dec-18": true}
	got := keepSet(plan)
	if len(got) != len(want) {
		t.Fatalf("0 last + 2 weekly kept %v, want %v", got, want)
	}
	for id := range want {
		if !got[id] {
			t.Fatalf("0 last + 2 weekly missing %s: %+v", id, plan)
		}
	}
	if !hasRule(plan, "dec-28", RuleCurrent) || !hasRule(plan, "dec-25", RuleWeekly) || !hasRule(plan, "dec-18", RuleWeekly) {
		t.Fatalf("unexpected weekly rules: %+v", plan.Rules)
	}

	plan, err = PlanRetention(points, RetentionPolicy{KeepLast: 2, WeeklyWeeks: 2, Timezone: "Asia/Irkutsk"}, now)
	if err != nil {
		t.Fatal(err)
	}
	want = map[string]bool{"dec-28": true, "dec-25": true, "dec-24": true, "dec-18": true}
	got = keepSet(plan)
	if len(got) != len(want) {
		t.Fatalf("2 last + 2 weekly kept %v, want %v", got, want)
	}
	for id := range want {
		if !got[id] {
			t.Fatalf("2 last + 2 weekly missing %s: %+v", id, plan)
		}
	}
	if !hasRule(plan, "dec-25", RuleKeepLast) || !hasRule(plan, "dec-25", RuleWeekly) || !hasRule(plan, "dec-24", RuleKeepLast) {
		t.Fatalf("rules not merged for intersecting rules: %+v", plan.Rules)
	}
}

func TestRetentionZeroPolicyKeepsCurrentAndProtected(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	points := []Point{
		{ID: "current", At: now.Add(-time.Hour), Verified: true},
		{ID: "held", At: now.Add(-24 * time.Hour), Verified: true, Held: true},
		{ID: "old", At: now.Add(-48 * time.Hour), Verified: true},
	}
	plan, err := PlanRetention(points, RetentionPolicy{}, now)
	if err != nil {
		t.Fatal(err)
	}
	keep := keepSet(plan)
	if !keep["current"] || !keep["held"] || keep["old"] {
		t.Fatalf("zero policy kept wrong snapshots: %+v", plan)
	}
	if len(plan.Delete) != 1 || plan.Delete[0] != "old" {
		t.Fatalf("zero policy delete plan wrong: %+v", plan)
	}

	unverifiedNewest := []Point{
		{ID: "new-broken", At: now.Add(-10 * time.Minute)},
		{ID: "current-good", At: now.Add(-time.Hour), Verified: true},
		{ID: "old", At: now.Add(-48 * time.Hour), Verified: true},
	}
	plan, err = PlanRetention(unverifiedNewest, RetentionPolicy{}, now)
	if err != nil {
		t.Fatal(err)
	}
	keep = keepSet(plan)
	if !keep["new-broken"] || !keep["current-good"] || keep["old"] {
		t.Fatalf("newest/current protection wrong: %+v", plan)
	}
	if !hasRule(plan, "new-broken", RuleNewest) || !hasRule(plan, "current-good", RuleCurrent) {
		t.Fatalf("protection rules missing: %+v", plan.Rules)
	}
}

func TestRetentionOneLastKeepsCurrentAndOneAdditional(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	points := []Point{
		{ID: "current", At: now.Add(-time.Hour), Verified: true},
		{ID: "additional", At: now.Add(-24 * time.Hour), Verified: true},
		{ID: "older", At: now.Add(-48 * time.Hour), Verified: true},
	}
	plan, err := PlanRetention(points, RetentionPolicy{KeepLast: 1}, now)
	if err != nil {
		t.Fatal(err)
	}
	keep := keepSet(plan)
	if !keep["current"] || !keep["additional"] || keep["older"] {
		t.Fatalf("one last must keep current and one additional: %+v", plan)
	}
	if !hasRule(plan, "current", RuleCurrent) || !hasRule(plan, "additional", RuleKeepLast) || hasRule(plan, "additional", RuleCurrent) {
		t.Fatalf("current consumed keep-last quota: %+v", plan.Rules)
	}
}

func TestRetentionEmptyPeriodsDoNotBackfill(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	points := []Point{
		{ID: "dec28", At: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC), Verified: true},
		{ID: "dec26", At: time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC), Verified: true},
	}
	plan, err := PlanRetention(points, RetentionPolicy{DailyDays: 2}, now)
	if err != nil {
		t.Fatal(err)
	}
	keep := keepSet(plan)
	if !keep["dec28"] || keep["dec26"] {
		t.Fatalf("empty period was backfilled outside the window: %+v", plan)
	}
	if !hasRule(plan, "dec28", RuleDaily) || !hasRule(plan, "dec28", RuleCurrent) {
		t.Fatalf("daily rule for previous day missing: %+v", plan.Rules)
	}
}

func TestRetentionWeekMonthYearAndTimezoneBoundaries(t *testing.T) {
	// Week starts Monday: current week is excluded as incomplete.
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	points := []Point{
		{ID: "sun", At: time.Date(2026, 12, 27, 23, 59, 0, 0, time.UTC), Verified: true},
		{ID: "mon-prev", At: time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC), Verified: true},
		{ID: "mon-current", At: time.Date(2026, 12, 28, 0, 1, 0, 0, time.UTC), Verified: true},
	}
	plan, err := PlanRetention(points, RetentionPolicy{WeeklyWeeks: 1}, now)
	if err != nil {
		t.Fatal(err)
	}
	keep := keepSet(plan)
	if !keep["sun"] || keep["mon-prev"] || !keep["mon-current"] {
		t.Fatalf("Monday week boundary or current-week exclusion wrong: %+v", plan)
	}

	// Asia/Irkutsk is UTC+8: 2026-12-31 16:30 UTC is already 2027-01-01 locally.
	now = time.Date(2026, 12, 31, 20, 0, 0, 0, time.UTC)
	points = []Point{
		{ID: "local-jan", At: time.Date(2026, 12, 31, 16, 30, 0, 0, time.UTC), Verified: true},
		{ID: "local-dec", At: time.Date(2026, 12, 31, 15, 30, 0, 0, time.UTC), Verified: true},
		{ID: "older-dec", At: time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC), Verified: true},
	}
	plan, err = PlanRetention(points, RetentionPolicy{MonthlyMonths: 1, YearlyYears: 1, Timezone: "Asia/Irkutsk"}, now)
	if err != nil {
		t.Fatal(err)
	}
	keep = keepSet(plan)
	if !keep["local-jan"] || !keep["local-dec"] || keep["older-dec"] {
		t.Fatalf("timezone month/year boundary wrong: %+v", plan)
	}
	if !hasRule(plan, "local-dec", RuleMonthly) || !hasRule(plan, "local-dec", RuleYearly) {
		t.Fatalf("monthly/yearly rules missing on timezone boundary: %+v", plan.Rules)
	}
}

func TestRetentionMinAgeAndUnverifiedSlots(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	points := []Point{
		{ID: "current", At: now.Add(-time.Hour), Verified: true},
		{ID: "unverified-recent", At: now.Add(-24 * time.Hour)},
		{ID: "recent", At: now.Add(-48 * time.Hour), Verified: true},
		{ID: "old", At: now.Add(-30 * 24 * time.Hour), Verified: true},
	}
	plan, err := PlanRetention(points, RetentionPolicy{KeepLast: 1}, now)
	if err != nil {
		t.Fatal(err)
	}
	keep := keepSet(plan)
	if !keep["current"] || !keep["recent"] || keep["unverified-recent"] || keep["old"] {
		t.Fatalf("unverified snapshot consumed keep-last slot: %+v", plan)
	}
	if !hasRule(plan, "recent", RuleKeepLast) {
		t.Fatalf("additional last rule missing: %+v", plan.Rules)
	}
	plan, err = PlanRetention(points, RetentionPolicy{MinAge: 5 * 24 * time.Hour}, now)
	if err != nil {
		t.Fatal(err)
	}
	keep = keepSet(plan)
	if !keep["current"] || !keep["unverified-recent"] || !keep["recent"] || keep["old"] {
		t.Fatalf("min-age handling wrong: %+v", plan)
	}
	if !hasRule(plan, "recent", RuleMinAge) {
		t.Fatalf("min-age rule missing: %+v", plan.Rules)
	}
}
