package db

import (
	"context"
	"time"
)

type WorkspaceOverviewQuery struct {
	OrganizationUUID string
	WorkspaceUUID    string
	Start            time.Time
	End              time.Time
	Timezone         string
}

type WorkspaceOverviewBucket struct {
	Date               string
	AgentID            string
	AgentName          string
	SessionCount       int64
	FailedSessionCount int64
	LastRunAt          time.Time
}

type WorkspaceOverviewData struct {
	AgentCount int64
	Buckets    []WorkspaceOverviewBucket
}

func (d *DB) LoadWorkspaceOverview(ctx context.Context, query WorkspaceOverviewQuery) (WorkspaceOverviewData, error) {
	rows, err := NewWorkspaceOverviewMapper(d.mapperDB).LoadOverview(ctx, query)
	if err != nil {
		return WorkspaceOverviewData{}, err
	}
	data := WorkspaceOverviewData{Buckets: []WorkspaceOverviewBucket{}}
	for _, row := range rows {
		data.AgentCount = row.AgentCount
		if row.Date == nil || row.AgentID == nil || row.AgentName == nil || row.SessionCount == nil || row.FailedSessionCount == nil || row.LastRunAt == nil {
			continue
		}
		data.Buckets = append(data.Buckets, WorkspaceOverviewBucket{
			Date:               *row.Date,
			AgentID:            *row.AgentID,
			AgentName:          *row.AgentName,
			SessionCount:       *row.SessionCount,
			FailedSessionCount: *row.FailedSessionCount,
			LastRunAt:          *row.LastRunAt,
		})
	}
	return data, nil
}
