package domain

import (
	"errors"
	"fmt"
	"sort"
	"time"
)

// Retention is a dry-run plan only. Deletion/prune requires a separate privileged executor.
type Point struct {
	ID       string
	At       time.Time
	Verified bool
	Held     bool
}
type RetentionPolicy struct {
	KeepLast      int
	DailyDays     int
	WeeklyWeeks   int
	MonthlyMonths int
	YearlyYears   int
	MinAge        time.Duration
	// Timezone selects calendar boundaries for daily, weekly, monthly and yearly buckets.
	// Empty means UTC so existing callers keep deterministic behavior.
	Timezone string
	// RetainAll disables deletion completely (the safe default for existing installations).
	RetainAll bool
}

const (
	RuleRetainAll = "retain_all"
	RuleHeld      = "held"
	RuleMinAge    = "min_age"
	RuleCurrent   = "current"
	RuleNewest    = "newest"
	RuleKeepLast  = "keep_last"
	RuleDaily     = "daily"
	RuleWeekly    = "weekly"
	RuleMonthly   = "monthly"
	RuleYearly    = "yearly"
)

// RetentionRule identifies a concrete protection or policy rule that kept a snapshot.
type RetentionRule struct {
	Kind    string
	Period  string
	Ordinal int
}

type RetentionPlan struct {
	Keep   []string `json:"keep"`
	Delete []string `json:"delete"`
	// Rules lists all applicable keep rules per snapshot ID in evaluation order.
	Rules map[string][]RetentionRule `json:"-"`
}

func localWeekStart(value time.Time) time.Time {
	weekday := int(value.Weekday())
	if weekday == 0 {
		weekday = 7
	}
	return time.Date(value.Year(), value.Month(), value.Day(), 0, 0, 0, 0, value.Location()).AddDate(0, 0, 1-weekday)
}

func PlanRetention(points []Point, policy RetentionPolicy, now time.Time) (RetentionPlan, error) {
	var plan RetentionPlan
	if now.IsZero() {
		return plan, errors.New("now is required")
	}
	if policy.KeepLast < 0 || policy.DailyDays < 0 || policy.WeeklyWeeks < 0 ||
		policy.MonthlyMonths < 0 || policy.YearlyYears < 0 || policy.MinAge < 0 {
		return plan, errors.New("negative retention policy")
	}
	location := time.UTC
	if policy.Timezone != "" {
		zone, err := time.LoadLocation(policy.Timezone)
		if err != nil {
			return plan, fmt.Errorf("unknown retention timezone %q", policy.Timezone)
		}
		location = zone
	}
	sorted := append([]Point(nil), points...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].At.Equal(sorted[j].At) {
			return sorted[i].ID < sorted[j].ID
		}
		return sorted[i].At.After(sorted[j].At)
	})
	seen := map[string]bool{}
	for _, p := range sorted {
		if p.ID == "" || p.At.IsZero() || p.At.After(now) {
			return plan, fmt.Errorf("invalid point %q", p.ID)
		}
		if seen[p.ID] {
			return plan, fmt.Errorf("duplicate point %q", p.ID)
		}
		seen[p.ID] = true
	}

	// The latest successfully verified copy is the current copy. The newest
	// snapshot overall is also kept as an existing safety protection.
	newestID := ""
	if len(sorted) > 0 {
		newestID = sorted[0].ID
	}
	currentID := ""
	for _, p := range sorted {
		if p.Verified {
			currentID = p.ID
			break
		}
	}

	nowLocal := now.In(location)
	dailyAllowed := map[string]bool{}
	if policy.DailyDays > 0 {
		midnight := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), 0, 0, 0, 0, location)
		for k := 1; k <= policy.DailyDays; k++ {
			dailyAllowed[midnight.AddDate(0, 0, -k).Format("2006-01-02")] = true
		}
	}
	weeklyAllowed := map[string]bool{}
	if policy.WeeklyWeeks > 0 {
		monday := localWeekStart(nowLocal)
		for k := 1; k <= policy.WeeklyWeeks; k++ {
			weeklyAllowed[monday.AddDate(0, 0, -7*k).Format("2006-01-02")] = true
		}
	}
	monthlyAllowed := map[string]bool{}
	if policy.MonthlyMonths > 0 {
		month := time.Date(nowLocal.Year(), nowLocal.Month(), 1, 0, 0, 0, 0, location)
		for k := 1; k <= policy.MonthlyMonths; k++ {
			monthlyAllowed[month.AddDate(0, -k, 0).Format("2006-01")] = true
		}
	}
	yearlyAllowed := map[string]bool{}
	if policy.YearlyYears > 0 {
		for k := 1; k <= policy.YearlyYears; k++ {
			yearlyAllowed[fmt.Sprintf("%04d", nowLocal.Year()-k)] = true
		}
	}

	keep := map[string]bool{}
	rules := map[string][]RetentionRule{}
	addRule := func(id string, rule RetentionRule) {
		for _, existing := range rules[id] {
			if existing == rule {
				return
			}
		}
		rules[id] = append(rules[id], rule)
	}
	additionalLast := 0
	dailyChosen := map[string]bool{}
	weeklyChosen := map[string]bool{}
	monthlyChosen := map[string]bool{}
	yearlyChosen := map[string]bool{}
	for _, p := range sorted {
		if policy.RetainAll {
			keep[p.ID] = true
			addRule(p.ID, RetentionRule{Kind: RuleRetainAll})
		}
		if p.Held {
			keep[p.ID] = true
			addRule(p.ID, RetentionRule{Kind: RuleHeld})
		}
		if policy.MinAge > 0 && now.Sub(p.At) < policy.MinAge {
			keep[p.ID] = true
			addRule(p.ID, RetentionRule{Kind: RuleMinAge})
		}
		if p.ID == currentID {
			keep[p.ID] = true
			addRule(p.ID, RetentionRule{Kind: RuleCurrent})
		}
		if p.ID == newestID {
			keep[p.ID] = true
			addRule(p.ID, RetentionRule{Kind: RuleNewest})
		}
		// Broken or unverified points must not consume retention slots for
		// usable copies. They remain eligible only when explicitly protected.
		if !p.Verified {
			continue
		}
		if p.ID != currentID && policy.KeepLast > 0 && additionalLast < policy.KeepLast {
			additionalLast++
			keep[p.ID] = true
			addRule(p.ID, RetentionRule{Kind: RuleKeepLast, Ordinal: additionalLast})
		}
		local := p.At.In(location)
		day := local.Format("2006-01-02")
		if policy.DailyDays > 0 && dailyAllowed[day] && !dailyChosen[day] {
			dailyChosen[day] = true
			keep[p.ID] = true
			addRule(p.ID, RetentionRule{Kind: RuleDaily, Period: day})
		}
		week := localWeekStart(local).Format("2006-01-02")
		if policy.WeeklyWeeks > 0 && weeklyAllowed[week] && !weeklyChosen[week] {
			weeklyChosen[week] = true
			keep[p.ID] = true
			addRule(p.ID, RetentionRule{Kind: RuleWeekly, Period: week})
		}
		month := local.Format("2006-01")
		if policy.MonthlyMonths > 0 && monthlyAllowed[month] && !monthlyChosen[month] {
			monthlyChosen[month] = true
			keep[p.ID] = true
			addRule(p.ID, RetentionRule{Kind: RuleMonthly, Period: month})
		}
		year := local.Format("2006")
		if policy.YearlyYears > 0 && yearlyAllowed[year] && !yearlyChosen[year] {
			yearlyChosen[year] = true
			keep[p.ID] = true
			addRule(p.ID, RetentionRule{Kind: RuleYearly, Period: year})
		}
	}
	for _, p := range sorted {
		if keep[p.ID] {
			plan.Keep = append(plan.Keep, p.ID)
		} else {
			plan.Delete = append(plan.Delete, p.ID)
		}
	}
	plan.Rules = rules
	return plan, nil
}
