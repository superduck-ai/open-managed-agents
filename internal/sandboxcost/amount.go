package sandboxcost

import (
	"fmt"
	"math/big"
	"time"
)

type Amount struct {
	Amount      string
	Currency    string
	Provisional bool
	AsOf        time.Time
}

type currencySum struct {
	currency string
	total    *big.Rat
}

func (s *currencySum) add(amount, currency string) error {
	value, ok := new(big.Rat).SetString(amount)
	if !ok {
		return fmt.Errorf("invalid sandbox cost amount %q", amount)
	}
	if s.total == nil {
		s.currency = currency
		s.total = new(big.Rat)
	}
	if s.currency != currency {
		return errMixedCurrencies
	}
	s.total.Add(s.total, value)
	return nil
}

func (s *currencySum) String() string {
	return s.total.FloatString(6)
}
