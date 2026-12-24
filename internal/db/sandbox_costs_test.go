package db

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestSandboxCostReportRejectsInvalidQuery(t *testing.T) {
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	queries := map[string]SandboxCostQuery{
		"缺少组织":    {StartingAt: start, EndingBefore: start.AddDate(0, 0, 1)},
		"结束不晚于开始": {OrganizationUUID: "org", StartingAt: start, EndingBefore: start},
		"超过 31 天": {OrganizationUUID: "org", StartingAt: start, EndingBefore: start.AddDate(0, 0, 32)},
	}
	for name, query := range queries {
		t.Run(name, func(t *testing.T) {
			if _, err := (&DB{}).SandboxCostReport(context.Background(), query); !errors.Is(err, ErrInvalidState) {
				t.Fatalf("error = %v", err)
			}
		})
	}
}
