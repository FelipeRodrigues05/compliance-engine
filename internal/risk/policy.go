// Package risk scores a money movement from the history of the people on both sides of
// it. It is pure: everything it needs is passed in, so the rules are cheap to test and
// the same input always produces the same score.
//
// The score runs from 0 (certainly fraudulent) to 100 (no risk found). Each side of a
// movement starts at 100 and loses points for every rule it trips; the movement gets
// the lower of the two side scores, so a risky recipient blocks a clean payer and the
// other way round.
package risk

import (
	"fmt"
	"slices"
	"time"

	"github.com/shopspring/decimal"
)

// Decision is what the bank must do with the movement.
type Decision string

const (
	// Approved lets the money move.
	Approved Decision = "APPROVED"
	// Review stops the movement and opens a case for a compliance analyst.
	Review Decision = "REVIEW"
	// Rejected stops the movement for good.
	Rejected Decision = "REJECTED"
)

// Side tells which party of the movement a reason applies to.
type Side string

// Sides of a movement.
const (
	SideDebit  Side = "DEBIT"
	SideCredit Side = "CREDIT"
	SideBoth   Side = "BOTH"
)

// Reason codes. They are part of the screening contract and stored with each screening.
const (
	ReasonInternalTransfer   = "INTERNAL_TRANSFER"
	ReasonKYCNotApproved     = "KYC_NOT_APPROVED"
	ReasonNewAccount         = "NEW_ACCOUNT"
	ReasonNoHistory          = "NO_HISTORY"
	ReasonAmountAboveProfile = "AMOUNT_ABOVE_PROFILE"
	ReasonCOAFThreshold      = "COAF_THRESHOLD"
	ReasonHighValue          = "HIGH_VALUE"
	ReasonHighVelocity       = "HIGH_VELOCITY"
	ReasonDailyVolume        = "DAILY_VOLUME"
	ReasonAMLHistory         = "AML_HISTORY"
	ReasonBalanceDrain       = "BALANCE_DRAIN"
	ReasonNightTime          = "NIGHT_TIME"
	ReasonMuleAccount        = "POSSIBLE_MULE_ACCOUNT"
	ReasonPreApproved        = "PRE_APPROVED_BY_ANALYST"
)

// Thresholds of the rules, in BRL.
var (
	// COAFThreshold is the amount from which a movement must be reported to COAF
	// (Brazil's financial intelligence unit) and is flagged for AML review.
	COAFThreshold   = decimal.NewFromInt(10_000)
	highValue       = decimal.NewFromInt(50_000)
	dailyVolumeCap  = decimal.NewFromInt(20_000)
	material        = decimal.NewFromInt(1_000)
	muleCreditFloor = decimal.NewFromInt(5_000)
	drainRatio      = decimal.RequireFromString("0.9")
)

// Party is one side of a movement together with what is known about its owner.
type Party struct {
	AccountID       int64
	UserID          int64
	AccountOpenedAt time.Time
	// Balance before the movement, as the bank sent it.
	Balance     decimal.Decimal
	KYCApproved bool
	// AML flags on any account of the owner.
	PendingAMLFlags  int
	ReportedAMLFlags int
	History          History
}

// History summarises the owner's past outgoing movements.
type History struct {
	// Executed debits in the last 90 days, from the bank's balance events.
	DebitCount90d int
	DebitTotal90d decimal.Decimal
	// Approved outgoing screenings, which include movements the bank is executing right
	// now and whose balance event has not arrived yet.
	DebitsLastHour  int
	DebitTotalToday decimal.Decimal
}

// AverageDebit is the mean executed debit over 90 days, or zero without history.
func (h History) AverageDebit() decimal.Decimal {
	if h.DebitCount90d == 0 {
		return decimal.Zero
	}
	return h.DebitTotal90d.Div(decimal.NewFromInt(int64(h.DebitCount90d)))
}

// Movement is money leaving Debit, arriving at Credit, or both (a transfer). A split
// payment has Debit and Credits instead of Credit: several recipients sharing Amount.
type Movement struct {
	Amount  decimal.Decimal
	Debit   *Party
	Credit  *Party
	Credits []CreditLeg
	At      time.Time
}

// CreditLeg is one recipient of a split payment and the part of the amount it receives.
type CreditLeg struct {
	Party  Party
	Amount decimal.Decimal
}

// MaxCredits bounds the recipients of one split payment.
const MaxCredits = 20

// Validate reports a movement that cannot be scored.
func (m Movement) Validate() error {
	if !m.Amount.IsPositive() {
		return fmt.Errorf("amount must be positive, got %s", m.Amount)
	}
	if m.Debit == nil && m.Credit == nil && len(m.Credits) == 0 {
		return fmt.Errorf("movement has neither a debit nor a credit side")
	}
	if len(m.Credits) == 0 {
		return nil
	}
	if m.Credit != nil {
		return fmt.Errorf("movement has both credit and credits")
	}
	if len(m.Credits) > MaxCredits {
		return fmt.Errorf("split payment has %d recipients, at most %d", len(m.Credits), MaxCredits)
	}
	total := decimal.Zero
	seen := make(map[int64]bool, len(m.Credits))
	for _, c := range m.Credits {
		if !c.Amount.IsPositive() {
			return fmt.Errorf("credit to account %d must be positive, got %s", c.Party.AccountID, c.Amount)
		}
		if seen[c.Party.AccountID] {
			return fmt.Errorf("account %d appears twice among the credits", c.Party.AccountID)
		}
		seen[c.Party.AccountID] = true
		total = total.Add(c.Amount)
	}
	if !total.Equal(m.Amount) {
		return fmt.Errorf("credits add up to %s, not the amount %s", total, m.Amount)
	}
	return nil
}

// Reason explains points taken off a side's score.
type Reason struct {
	Side   Side   `json:"side"`
	Code   string `json:"code"`
	Points int    `json:"points"`
	Detail string `json:"detail"`
}

// Assessment is the outcome of scoring one movement.
type Assessment struct {
	Score    int      `json:"score"`
	Decision Decision `json:"decision"`
	Reasons  []Reason `json:"reasons"`
}

// Policy turns a score into a decision. Scores up to RejectMax are rejected, up to
// ReviewMax go to manual review, and anything higher is approved.
type Policy struct {
	RejectMax int
	ReviewMax int
	// Location defines "today" and "night" for the time-based rules.
	Location *time.Location
}

// DefaultPolicy returns the bank's bands: 0-50 rejected, 51-80 manual review, 81-100 approved.
func DefaultPolicy(loc *time.Location) Policy {
	return Policy{RejectMax: 50, ReviewMax: 80, Location: loc}
}

// Validate reports thresholds that do not split 0-100 into three bands.
func (p Policy) Validate() error {
	if p.RejectMax < 0 || p.ReviewMax > 100 || p.RejectMax >= p.ReviewMax {
		return fmt.Errorf("need 0 <= rejectMax < reviewMax <= 100, got %d and %d", p.RejectMax, p.ReviewMax)
	}
	if p.Location == nil {
		return fmt.Errorf("policy has no time zone")
	}
	return nil
}

// Decide maps a score to a decision.
func (p Policy) Decide(score int) Decision {
	switch {
	case score <= p.RejectMax:
		return Rejected
	case score <= p.ReviewMax:
		return Review
	default:
		return Approved
	}
}

// Assess scores the movement. The movement must be valid.
func (p Policy) Assess(m Movement) Assessment {
	// Money moving between two accounts of the same person carries no AML or fraud risk
	// of its own (savings, investments, the user's own transfers).
	if m.Debit != nil && m.internal() {
		return Assessment{
			Score:    100,
			Decision: Approved,
			Reasons:  []Reason{{Side: SideBoth, Code: ReasonInternalTransfer, Detail: "both accounts belong to the same user"}},
		}
	}

	score := 100
	var reasons []Reason
	if m.Debit != nil {
		r := p.debitReasons(m.Amount, *m.Debit, m.At)
		score = min(score, scoreOf(r))
		reasons = append(reasons, r...)
	}
	if m.Credit != nil {
		r := creditReasons(m.Amount, *m.Credit, m.At)
		score = min(score, scoreOf(r))
		reasons = append(reasons, r...)
	}
	// Each recipient of a split payment is scored on what it receives; the payer on the
	// total, so splitting a payment does not slip it under the COAF threshold.
	for _, c := range m.Credits {
		r := creditReasons(c.Amount, c.Party, m.At)
		for i := range r {
			r[i].Detail = fmt.Sprintf("account %d: %s", c.Party.AccountID, r[i].Detail)
		}
		score = min(score, scoreOf(r))
		reasons = append(reasons, r...)
	}
	// Largest penalty first: that is what an analyst reads first.
	slices.SortStableFunc(reasons, func(a, b Reason) int { return b.Points - a.Points })
	if reasons == nil {
		reasons = []Reason{}
	}
	return Assessment{Score: score, Decision: p.Decide(score), Reasons: reasons}
}

// internal reports money that stays with the payer's owner: every recipient is the payer.
func (m Movement) internal() bool {
	if m.Credit != nil {
		return m.Debit.UserID == m.Credit.UserID
	}
	if len(m.Credits) == 0 {
		return false
	}
	for _, c := range m.Credits {
		if c.Party.UserID != m.Debit.UserID {
			return false
		}
	}
	return true
}

func scoreOf(reasons []Reason) int {
	score := 100
	for _, r := range reasons {
		score -= r.Points
	}
	return max(0, score)
}

// debitReasons scores the payer: is this payment normal for this person?
func (p Policy) debitReasons(amount decimal.Decimal, payer Party, at time.Time) []Reason {
	var out []Reason
	add := func(code string, points int, format string, args ...any) {
		out = append(out, Reason{Side: SideDebit, Code: code, Points: points, Detail: fmt.Sprintf(format, args...)})
	}

	if !payer.KYCApproved {
		add(ReasonKYCNotApproved, 20, "payer has no approved KYC")
	}
	out = append(out, accountAgeReason(SideDebit, payer.AccountOpenedAt, at)...)

	h := payer.History
	if h.DebitCount90d == 0 {
		if amount.GreaterThanOrEqual(material) {
			add(ReasonNoHistory, 10, "first outgoing movement in 90 days is R$%s", amount.StringFixed(2))
		}
	} else if avg := h.AverageDebit(); avg.IsPositive() {
		ratio := amount.Div(avg)
		switch {
		case ratio.GreaterThan(decimal.NewFromInt(10)):
			add(ReasonAmountAboveProfile, 25, "amount is %sx the 90-day average of R$%s", ratio.StringFixed(1), avg.StringFixed(2))
		case ratio.GreaterThan(decimal.NewFromInt(3)):
			add(ReasonAmountAboveProfile, 15, "amount is %sx the 90-day average of R$%s", ratio.StringFixed(1), avg.StringFixed(2))
		}
	}

	out = append(out, valueReasons(SideDebit, amount)...)

	switch {
	case h.DebitsLastHour >= 10:
		add(ReasonHighVelocity, 30, "%d outgoing movements in the last hour", h.DebitsLastHour)
	case h.DebitsLastHour >= 5:
		add(ReasonHighVelocity, 15, "%d outgoing movements in the last hour", h.DebitsLastHour)
	}

	if total := h.DebitTotalToday.Add(amount); total.GreaterThan(dailyVolumeCap) {
		add(ReasonDailyVolume, 15, "R$%s sent today including this movement", total.StringFixed(2))
	}

	out = append(out, amlReasons(SideDebit, payer)...)

	if amount.GreaterThanOrEqual(material) && payer.Balance.IsPositive() &&
		amount.GreaterThanOrEqual(payer.Balance.Mul(drainRatio)) {
		add(ReasonBalanceDrain, 10, "movement takes at least 90%% of the R$%s balance", payer.Balance.StringFixed(2))
	}

	if hour := at.In(p.Location).Hour(); (hour >= 22 || hour < 6) && amount.GreaterThanOrEqual(material) {
		add(ReasonNightTime, 10, "R$%s at %02dh local time", amount.StringFixed(2), hour)
	}
	return out
}

// creditReasons scores the recipient: is this account being used to receive dirty money?
func creditReasons(amount decimal.Decimal, payee Party, at time.Time) []Reason {
	var out []Reason
	if !payee.KYCApproved && amount.GreaterThanOrEqual(material) {
		out = append(out, Reason{Side: SideCredit, Code: ReasonKYCNotApproved, Points: 20,
			Detail: "recipient has no approved KYC"})
	}
	out = append(out, valueReasons(SideCredit, amount)...)
	if at.Sub(payee.AccountOpenedAt) < 7*24*time.Hour && amount.GreaterThanOrEqual(muleCreditFloor) {
		out = append(out, Reason{Side: SideCredit, Code: ReasonMuleAccount, Points: 15,
			Detail: fmt.Sprintf("account opened less than 7 days ago receives R$%s", amount.StringFixed(2))})
	}
	return append(out, amlReasons(SideCredit, payee)...)
}

func accountAgeReason(side Side, openedAt, at time.Time) []Reason {
	age := at.Sub(openedAt)
	switch {
	case age < 7*24*time.Hour:
		return []Reason{{Side: side, Code: ReasonNewAccount, Points: 10, Detail: "account opened less than 7 days ago"}}
	case age < 30*24*time.Hour:
		return []Reason{{Side: side, Code: ReasonNewAccount, Points: 5, Detail: "account opened less than 30 days ago"}}
	}
	return nil
}

func valueReasons(side Side, amount decimal.Decimal) []Reason {
	switch {
	case amount.GreaterThanOrEqual(highValue):
		return []Reason{{Side: side, Code: ReasonHighValue, Points: 30,
			Detail: fmt.Sprintf("R$%s is at least R$%s", amount.StringFixed(2), highValue.StringFixed(2))}}
	case amount.GreaterThanOrEqual(COAFThreshold):
		return []Reason{{Side: side, Code: ReasonCOAFThreshold, Points: 15,
			Detail: fmt.Sprintf("R$%s reaches the COAF reporting threshold", amount.StringFixed(2))}}
	}
	return nil
}

func amlReasons(side Side, p Party) []Reason {
	switch {
	case p.ReportedAMLFlags > 0:
		return []Reason{{Side: side, Code: ReasonAMLHistory, Points: 50,
			Detail: fmt.Sprintf("%d movement(s) of this user were reported to COAF", p.ReportedAMLFlags)}}
	case p.PendingAMLFlags > 0:
		return []Reason{{Side: side, Code: ReasonAMLHistory, Points: 10,
			Detail: fmt.Sprintf("%d AML flag(s) of this user await review", p.PendingAMLFlags)}}
	}
	return nil
}
