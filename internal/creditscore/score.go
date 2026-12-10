// Package creditscore computes the 300-1000 credit score the bank shows its customers.
// It is the score of the former Java CreditScoreService, unchanged.
package creditscore

import (
	"time"

	"github.com/shopspring/decimal"
)

// Unverified is the score of a user without approved KYC.
const Unverified = 300

const (
	base     = 400
	maxScore = 1000

	kycApprovedBonus      = 100
	multipleAccountsBonus = 100
	balanceTierOneBonus   = 200
	balanceTierTwoBonus   = 100
	tenureBonus           = 100

	minAccountsForBonus = 2
	tenureMonths        = 6
)

var (
	tierOne = decimal.NewFromInt(1000)
	tierTwo = decimal.NewFromInt(5000)
)

// Account is what the score needs to know about one account of the user.
type Account struct {
	Balance  decimal.Decimal
	OpenedAt time.Time
}

// Calculate scores a user. Without approved KYC or without accounts it is Unverified.
func Calculate(kycApproved bool, accounts []Account, now time.Time) int {
	if !kycApproved || len(accounts) == 0 {
		return Unverified
	}

	score := base + kycApprovedBonus
	if len(accounts) >= minAccountsForBonus {
		score += multipleAccountsBonus
	}
	if anyAccount(accounts, func(a Account) bool { return a.Balance.GreaterThan(tierOne) }) {
		score += balanceTierOneBonus
	}
	if anyAccount(accounts, func(a Account) bool { return a.Balance.GreaterThan(tierTwo) }) {
		score += balanceTierTwoBonus
	}
	threshold := now.AddDate(0, -tenureMonths, 0)
	if anyAccount(accounts, func(a Account) bool { return a.OpenedAt.Before(threshold) }) {
		score += tenureBonus
	}
	return min(maxScore, score)
}

func anyAccount(accounts []Account, pred func(Account) bool) bool {
	for _, a := range accounts {
		if pred(a) {
			return true
		}
	}
	return false
}
