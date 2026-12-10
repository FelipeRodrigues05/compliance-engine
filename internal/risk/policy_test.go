package risk

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

var (
	saoPaulo = mustLocation("America/Sao_Paulo")
	// 14h in São Paulo: outside the night window.
	afternoon = time.Date(2026, 12, 10, 17, 0, 0, 0, time.UTC)
)

func mustLocation(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return loc
}

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

// established is a verified customer with a year of normal activity.
func established(userID int64) *Party {
	return &Party{
		AccountID:       userID * 10,
		UserID:          userID,
		AccountOpenedAt: afternoon.AddDate(-1, 0, 0),
		Balance:         dec("5000"),
		KYCApproved:     true,
		History: History{
			DebitCount90d:   30,
			DebitTotal90d:   dec("15000"), // average R$500
			DebitTotalToday: decimal.Zero,
		},
	}
}

func TestAssess(t *testing.T) {
	policy := DefaultPolicy(saoPaulo)

	tests := []struct {
		name      string
		movement  func() Movement
		wantScore int
		wantDec   Decision
		wantCodes []string
	}{
		{
			name: "routine payment of an established customer is approved untouched",
			movement: func() Movement {
				return Movement{Amount: dec("150"), Debit: established(1), Credit: established(2), At: afternoon}
			},
			wantScore: 100, wantDec: Approved,
		},
		{
			name: "moving money between two accounts of the same user is internal",
			movement: func() Movement {
				from, to := established(1), established(1)
				from.KYCApproved = false
				return Movement{Amount: dec("90000"), Debit: from, Credit: to, At: afternoon}
			},
			wantScore: 100, wantDec: Approved, wantCodes: []string{ReasonInternalTransfer},
		},
		{
			name: "new verified customer paying a small amount is approved",
			movement: func() Movement {
				p := established(1)
				p.AccountOpenedAt = afternoon.Add(-48 * time.Hour)
				p.History = History{}
				return Movement{Amount: dec("50"), Debit: p, At: afternoon}
			},
			wantScore: 90, wantDec: Approved, wantCodes: []string{ReasonNewAccount},
		},
		{
			name: "new customer without KYC goes to review",
			movement: func() Movement {
				p := established(1)
				p.AccountOpenedAt = afternoon.Add(-48 * time.Hour)
				p.KYCApproved = false
				p.History = History{}
				return Movement{Amount: dec("50"), Debit: p, At: afternoon}
			},
			wantScore: 70, wantDec: Review, wantCodes: []string{ReasonKYCNotApproved, ReasonNewAccount},
		},
		{
			name: "amount far above the customer's profile and over COAF goes to review",
			movement: func() Movement {
				payer := established(1)
				payer.Balance = dec("50000")
				return Movement{Amount: dec("12000"), Debit: payer, Credit: established(2), At: afternoon}
			},
			// 24x the average (-25), COAF on both sides (-15): debit 60, credit 85.
			wantScore: 60, wantDec: Review, wantCodes: []string{ReasonAmountAboveProfile, ReasonCOAFThreshold, ReasonCOAFThreshold},
		},
		{
			name: "user already reported to COAF is rejected",
			movement: func() Movement {
				p := established(1)
				p.ReportedAMLFlags = 1
				return Movement{Amount: dec("100"), Debit: p, At: afternoon}
			},
			wantScore: 50, wantDec: Rejected, wantCodes: []string{ReasonAMLHistory},
		},
		{
			name: "burst of payments drains the account at night: rejected",
			movement: func() Movement {
				p := established(1)
				p.Balance = dec("4000")
				p.History.DebitsLastHour = 12
				night := time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC) // 03h in São Paulo
				return Movement{Amount: dec("3900"), Debit: p, At: night}
			},
			// velocity -30, 7.8x average -15, drain -10, night -10.
			wantScore: 35, wantDec: Rejected,
			wantCodes: []string{ReasonHighVelocity, ReasonAmountAboveProfile, ReasonBalanceDrain, ReasonNightTime},
		},
		{
			name: "fresh account receiving a large sum looks like a mule",
			movement: func() Movement {
				payee := established(2)
				payee.AccountOpenedAt = afternoon.Add(-24 * time.Hour)
				payee.KYCApproved = false
				return Movement{Amount: dec("8000"), Credit: payee, At: afternoon}
			},
			wantScore: 65, wantDec: Review, wantCodes: []string{ReasonKYCNotApproved, ReasonMuleAccount},
		},
		{
			name: "daily volume counts movements approved earlier today",
			movement: func() Movement {
				p := established(1)
				p.History.DebitTotalToday = dec("19800")
				return Movement{Amount: dec("300"), Debit: p, At: afternoon}
			},
			wantScore: 85, wantDec: Approved, wantCodes: []string{ReasonDailyVolume},
		},
		{
			name: "high value beats the COAF rule instead of adding to it",
			movement: func() Movement {
				p := established(1)
				p.History = History{DebitCount90d: 10, DebitTotal90d: dec("600000")}
				p.Balance = dec("1000000")
				return Movement{Amount: dec("60000"), Debit: p, At: afternoon}
			},
			wantScore: 55, wantDec: Review, wantCodes: []string{ReasonHighValue, ReasonDailyVolume},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := policy.Assess(tt.movement())
			if got.Score != tt.wantScore || got.Decision != tt.wantDec {
				t.Fatalf("score/decision = %d/%s, want %d/%s; reasons %+v", got.Score, got.Decision, tt.wantScore, tt.wantDec, got.Reasons)
			}
			if len(got.Reasons) != len(tt.wantCodes) {
				t.Fatalf("reasons = %+v, want codes %v", got.Reasons, tt.wantCodes)
			}
			for i, code := range tt.wantCodes {
				if got.Reasons[i].Code != code {
					t.Errorf("reason[%d] = %s, want %s (all: %+v)", i, got.Reasons[i].Code, code, got.Reasons)
				}
			}
		})
	}
}

func TestDecideBands(t *testing.T) {
	policy := DefaultPolicy(saoPaulo)
	for score, want := range map[int]Decision{
		0: Rejected, 50: Rejected, 51: Review, 80: Review, 81: Approved, 100: Approved,
	} {
		if got := policy.Decide(score); got != want {
			t.Errorf("Decide(%d) = %s, want %s", score, got, want)
		}
	}
}

func TestPolicyValidate(t *testing.T) {
	if err := DefaultPolicy(saoPaulo).Validate(); err != nil {
		t.Fatalf("default policy invalid: %v", err)
	}
	for _, p := range []Policy{
		{RejectMax: 80, ReviewMax: 50, Location: saoPaulo},
		{RejectMax: -1, ReviewMax: 50, Location: saoPaulo},
		{RejectMax: 50, ReviewMax: 101, Location: saoPaulo},
		{RejectMax: 50, ReviewMax: 80},
	} {
		if p.Validate() == nil {
			t.Errorf("policy %+v accepted", p)
		}
	}
}

func TestMovementValidate(t *testing.T) {
	if (Movement{Amount: dec("0"), Debit: established(1)}).Validate() == nil {
		t.Error("zero amount accepted")
	}
	if (Movement{Amount: dec("10")}).Validate() == nil {
		t.Error("movement without sides accepted")
	}
	if err := (Movement{Amount: dec("10"), Credit: established(1)}).Validate(); err != nil {
		t.Errorf("credit-only movement rejected: %v", err)
	}
}
