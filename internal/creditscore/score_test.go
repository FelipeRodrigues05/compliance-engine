package creditscore

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

func TestCalculate(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	old := now.AddDate(-1, 0, 0)
	recent := now.AddDate(0, -1, 0)
	acc := func(balance int64, openedAt time.Time) Account {
		return Account{Balance: decimal.NewFromInt(balance), OpenedAt: openedAt}
	}

	tests := []struct {
		name     string
		kyc      bool
		accounts []Account
		want     int
	}{
		{"no KYC", false, []Account{acc(10_000, old)}, Unverified},
		{"no accounts", true, nil, Unverified},
		{"KYC and one new empty account", true, []Account{acc(0, recent)}, 500},
		{"two accounts", true, []Account{acc(0, recent), acc(0, recent)}, 600},
		{"balance exactly 1000 is not above tier one", true, []Account{acc(1000, recent)}, 500},
		{"tier one balance", true, []Account{acc(1001, recent)}, 700},
		{"tier two balance", true, []Account{acc(5001, recent)}, 800},
		{"everything", true, []Account{acc(6000, old), acc(0, recent)}, 1000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Calculate(tt.kyc, tt.accounts, now); got != tt.want {
				t.Fatalf("Calculate = %d, want %d", got, tt.want)
			}
		})
	}
}
