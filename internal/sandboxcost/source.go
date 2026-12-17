package sandboxcost

import (
	"context"
	"time"
)

type CurrentCostObservation struct {
	ExternalID  string
	Amount      string
	Currency    string
	Provisional bool
	AsOf        time.Time
	StableAfter time.Time
}

type CurrentCosts struct {
	Observations []CurrentCostObservation
	Missing      []string
}

type CurrentCostSource interface {
	CurrentCosts(ctx context.Context, externalIDs []string) (CurrentCosts, error)
}

type TimeWindow struct {
	Start time.Time
	End   time.Time
}

type SessionDayCost struct {
	SessionUUID string
	Day         time.Time
	Amount      string
	Currency    string
	Provisional bool
}

type DailyCosts struct {
	Days []SessionDayCost
	AsOf time.Time
}

type DailyCostSource interface {
	CorrectionWindow() time.Duration
	DailyCosts(ctx context.Context, window TimeWindow) (DailyCosts, error)
}
