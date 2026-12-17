package db

import (
	"errors"
	"testing"
	"time"
)

func TestValidateSandboxCostQuery(t *testing.T) {
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	valid := SandboxCostQuery{OrganizationUUID: "org", GroupBy: SandboxCostGroupWorkspace, StartingAt: start, EndingBefore: start.AddDate(0, 0, 30)}
	failures := map[string]func(*SandboxCostQuery){
		"缺少组织":    func(q *SandboxCostQuery) { q.OrganizationUUID = "" },
		"结束早于开始":  func(q *SandboxCostQuery) { q.EndingBefore = q.StartingAt },
		"超过 31 天": func(q *SandboxCostQuery) { q.EndingBefore = q.StartingAt.AddDate(0, 0, 32) },
		"未知分组":    func(q *SandboxCostQuery) { q.GroupBy = "model" },
	}
	for name, change := range failures {
		t.Run(name, func(t *testing.T) {
			query := valid
			change(&query)
			if err := validateSandboxCostQuery(query); !errors.Is(err, ErrInvalidState) {
				t.Fatalf("error = %v", err)
			}
		})
	}
	for name, days := range map[string]int{"最近 30 天": 30, "31 天的月份": 31} {
		t.Run(name, func(t *testing.T) {
			query := valid
			query.GroupBy = SandboxCostGroupSession
			query.EndingBefore = start.AddDate(0, 0, days)
			if err := validateSandboxCostQuery(query); err != nil {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestSandboxCostWindowClampsToEnabledSince(t *testing.T) {
	enabledSince := time.Date(2026, 12, 5, 13, 0, 0, 0, time.UTC)
	start := laterUTCDay(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), enabledSince)
	if want := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC); !start.Equal(want) {
		t.Fatalf("start = %v", start)
	}
	end := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	days := sandboxCostDaysWithin([]SandboxCostDay{
		{SessionUUID: "before", UsageDate: "2026-12-04", Currency: "CNY", Amount: "1"},
		{SessionUUID: "invalid", UsageDate: "12/05", Currency: "CNY", Amount: "1"},
		{SessionUUID: "after", UsageDate: "2026-12-10", Currency: "CNY", Amount: "1"},
		{SessionUUID: "inside", UsageDate: "2026-12-05", Currency: "CNY", Amount: "1", Provisional: true},
	}, start, end)
	if len(days) != 1 || days[0].SessionUUID != "inside" || !days[0].Provisional {
		t.Fatalf("days = %+v", days)
	}
	later := laterUTCDay(time.Date(2026, 12, 8, 6, 0, 0, 0, time.UTC), enabledSince)
	if !later.Equal(time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("later = %v", later)
	}
}

func TestAggregateSandboxCostRows(t *testing.T) {
	t.Run("非法金额", func(t *testing.T) {
		if _, err := aggregateSandboxCostRows([]sandboxCostReportRow{{Amount: "x"}}); err == nil {
			t.Fatal("accepted invalid amount")
		}
	})
	t.Run("按日、币种与分组聚合且不跨币种相加", func(t *testing.T) {
		report, err := aggregateSandboxCostRows([]sandboxCostReportRow{
			{UsageDate: "2026-12-08", Currency: "CNY", GroupID: "a", GroupLabel: "A", Amount: "1.000000"},
			{UsageDate: "2026-12-08", Currency: "CNY", GroupID: "b", GroupLabel: "B", Amount: "2.500000", Provisional: true},
			{UsageDate: "2026-12-08", Currency: "USD", GroupID: "a", GroupLabel: "A", Amount: "0.100000"},
			{UsageDate: "2026-12-09", Currency: "CNY", GroupID: "a", GroupLabel: "A", Amount: "3.000000"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(report.Totals) != 2 || report.Totals[0] != (SandboxCostAmount{Currency: "CNY", Amount: "6.500000"}) || report.Totals[1] != (SandboxCostAmount{Currency: "USD", Amount: "0.100000"}) {
			t.Fatalf("totals = %+v", report.Totals)
		}
		if len(report.Daily) != 3 || report.Daily[0].Amount != "3.500000" || !report.Daily[0].Provisional || len(report.Daily[0].Groups) != 2 || report.Daily[2].Provisional {
			t.Fatalf("daily = %+v", report.Daily)
		}
		if len(report.Groups) != 3 || report.Groups[0] != (SandboxCostGroup{ID: "a", Label: "A", Currency: "CNY", Amount: "4.000000"}) {
			t.Fatalf("groups = %+v", report.Groups)
		}
	})
}
