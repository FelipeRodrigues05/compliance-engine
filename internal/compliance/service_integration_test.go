package compliance

// Integration tests against a real PostgreSQL. They run when COMPLIANCE_TEST_DATABASE_URL
// is set (make test-integration starts a throwaway database) and are skipped otherwise.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/FelipeRodrigues05/compliance-engine/internal/events"
	"github.com/FelipeRodrigues05/compliance-engine/internal/postgres"
	"github.com/FelipeRodrigues05/compliance-engine/internal/risk"
)

func newTestService(t *testing.T) (*Service, *postgres.Store) {
	t.Helper()
	url := os.Getenv("COMPLIANCE_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("COMPLIANCE_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	store, err := postgres.Open(ctx, url, 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	if _, err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.InTx(ctx, func(q *postgres.Queries) error {
		return q.Truncate(ctx)
	}); err != nil {
		t.Fatal(err)
	}
	loc, _ := time.LoadLocation("America/Sao_Paulo")
	svc := NewService(store, risk.DefaultPolicy(loc), 24*time.Hour, slog.New(slog.NewTextHandler(io.Discard, nil)))
	// Afternoon in São Paulo, so the night rule stays out of the way.
	svc.now = func() time.Time { return time.Date(2026, 12, 10, 17, 0, 0, 0, time.UTC) }
	return svc, store
}

func envelope(t *testing.T, eventType string, payload any) events.Envelope {
	t.Helper()
	e, err := events.New(eventType, payload, nil)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func outboxTypes(t *testing.T, store *postgres.Store) []string {
	t.Helper()
	rows, err := store.Q().ClaimOutbox(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range rows {
		out = append(out, r.EventType)
	}
	return out
}

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func TestProjectionsAndAMLFlag(t *testing.T) {
	svc, store := newTestService(t)
	ctx := context.Background()
	opened := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(svc.HandleBankEvent(ctx, envelope(t, events.UserCreated, events.UserCreatedPayload{UserID: 1, CreatedAt: opened})))
	must(svc.HandleBankEvent(ctx, envelope(t, events.AccountOpened, events.AccountOpenedPayload{
		AccountID: 10, UserID: 1, OpenedAt: opened, Balance: decimal.Zero, Version: 0,
	})))

	txID := int64(99)
	big := envelope(t, events.AccountBalanceChanged, events.BalanceChangedPayload{
		AccountID: 10, UserID: 1, OpenedAt: opened, Amount: dec("-12000.00"), Balance: dec("3000.00"), Version: 5, TransactionID: &txID,
	})
	must(svc.HandleBankEvent(ctx, big))
	must(svc.HandleBankEvent(ctx, big)) // redelivery: no second movement, no second flag

	// An older balance arriving late must not overwrite the newer one.
	must(svc.HandleBankEvent(ctx, envelope(t, events.AccountBalanceChanged, events.BalanceChangedPayload{
		AccountID: 10, UserID: 1, OpenedAt: opened, Amount: dec("100"), Balance: dec("15000"), Version: 4,
	})))

	accounts, err := store.Q().ListAccounts(ctx, 1)
	must(err)
	if len(accounts) != 1 || !accounts[0].Balance.Equal(dec("3000")) || accounts[0].Version != 5 {
		t.Fatalf("account projection = %+v, want balance 3000 at version 5", accounts)
	}

	flags, err := svc.AMLFlags(ctx, "PENDING_REVIEW", 10)
	must(err)
	if len(flags) != 1 || !flags[0].Amount.Equal(dec("12000")) || flags[0].TransactionID == nil || *flags[0].TransactionID != 99 {
		t.Fatalf("flags = %+v, want one R$12000 flag for transaction 99", flags)
	}
	if got := outboxTypes(t, store); len(got) != 1 || got[0] != events.AMLFlagged {
		t.Fatalf("outbox = %v, want one %s", got, events.AMLFlagged)
	}

	risk, err := store.Q().LoadUserRisk(ctx, 1, svc.now(), svc.now().Add(-time.Hour))
	must(err)
	if risk.DebitCount90d != 1 || !risk.DebitTotal90d.Equal(dec("12000")) || risk.PendingAMLFlags != 1 {
		t.Fatalf("user risk = %+v", risk)
	}

	if _, err := svc.ReviewAMLFlag(ctx, flags[0].ID, true, "backoffice"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ReviewAMLFlag(ctx, flags[0].ID, false, "backoffice"); !errors.Is(err, ErrAlreadyReviewed) {
		t.Fatalf("second review: %v, want ErrAlreadyReviewed", err)
	}
	if err := svc.HandleBankEvent(ctx, envelope(t, "user.deleted", map[string]int{"userId": 1})); !errors.Is(err, ErrUnsupportedEvent) {
		t.Fatalf("unknown event: %v, want ErrUnsupportedEvent", err)
	}
}

func screeningRequest(t *testing.T, amount string, debit, credit *events.ScreeningParty) events.Envelope {
	return envelope(t, events.ScreeningRequested, events.ScreeningRequest{Amount: dec(amount), Debit: debit, Credit: credit})
}

func TestScreeningReviewAndPreApproval(t *testing.T) {
	svc, store := newTestService(t)
	ctx := context.Background()
	recent := svc.now().Add(-48 * time.Hour)
	payer := &events.ScreeningParty{AccountID: 10, UserID: 1, AccountOpenedAt: recent, Balance: dec("20000")}
	payee := &events.ScreeningParty{AccountID: 20, UserID: 2, AccountOpenedAt: recent.AddDate(-1, 0, 0), Balance: dec("100")}

	// Payer: no KYC (-20), account 2 days old (-10), first large payment (-10) = 60.
	// Payee: no KYC on R$8500 (-20) = 80. The movement gets the lower: review.
	first := screeningRequest(t, "8500", payer, payee)
	d, err := svc.Screen(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	if d.Decision != string(risk.Review) || d.Score != 60 {
		t.Fatalf("decision = %+v, want REVIEW with score 60", d)
	}

	again, err := svc.Screen(ctx, first)
	if err != nil || again.ScreeningID != d.ScreeningID || again.Score != d.Score {
		t.Fatalf("redelivered request got %+v (%v), want the stored decision %+v", again, err, d)
	}
	if got := outboxTypes(t, store); len(got) != 1 || got[0] != events.TransactionHeld {
		t.Fatalf("outbox = %v, want one %s", got, events.TransactionHeld)
	}

	cases, err := svc.PendingReviews(ctx, 10)
	if err != nil || len(cases) != 1 {
		t.Fatalf("pending reviews = %v (%v)", cases, err)
	}
	if _, err := svc.DecideReview(ctx, d.ScreeningID, true, "backoffice", "called the customer"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.DecideReview(ctx, d.ScreeningID, false, "backoffice", ""); !errors.Is(err, ErrAlreadyReviewed) {
		t.Fatalf("second decision: %v, want ErrAlreadyReviewed", err)
	}

	// The customer retries the same movement: approved once by the analyst's decision.
	retry, err := svc.Screen(ctx, screeningRequest(t, "8500", payer, payee))
	if err != nil {
		t.Fatal(err)
	}
	if retry.Decision != string(risk.Approved) || !hasReason(retry, risk.ReasonPreApproved) {
		t.Fatalf("retry = %+v, want APPROVED by pre-approval", retry)
	}
	// A different amount does not match the pre-approval.
	other, err := svc.Screen(ctx, screeningRequest(t, "8400", payer, payee))
	if err != nil || other.Decision == string(risk.Approved) {
		t.Fatalf("different amount = %+v (%v), want held", other, err)
	}
	// The pre-approval is used up.
	third, err := svc.Screen(ctx, screeningRequest(t, "8500", payer, payee))
	if err != nil || third.Decision == string(risk.Approved) {
		t.Fatalf("second retry = %+v (%v), want held again", third, err)
	}
}

func TestReleaseConsumesTheNamedPreApproval(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	recent := svc.now().Add(-48 * time.Hour)
	payer := &events.ScreeningParty{AccountID: 10, UserID: 1, AccountOpenedAt: recent, Balance: dec("20000")}
	payee := &events.ScreeningParty{AccountID: 20, UserID: 2, AccountOpenedAt: recent.AddDate(-1, 0, 0), Balance: dec("100")}

	// Two identical movements held, then both approved: two pre-approvals for the same
	// movement. (Approving the first before screening the second would let the second
	// through on the first's approval.)
	var cases []uuid.UUID
	for range 2 {
		d, err := svc.Screen(ctx, screeningRequest(t, "8500", payer, payee))
		if err != nil || d.Decision != string(risk.Review) {
			t.Fatalf("decision = %+v (%v), want REVIEW", d, err)
		}
		cases = append(cases, d.ScreeningID)
	}
	for _, id := range cases {
		if _, err := svc.DecideReview(ctx, id, true, "backoffice", ""); err != nil {
			t.Fatal(err)
		}
	}

	// Releasing the second case consumes its own approval, not the older one.
	second := cases[1]
	release := envelope(t, events.ScreeningRequested, events.ScreeningRequest{
		Amount: dec("8500"), Debit: payer, Credit: payee, PreApprovalID: &second})
	d, err := svc.Screen(ctx, release)
	if err != nil || d.Decision != string(risk.Approved) {
		t.Fatalf("release = %+v (%v), want APPROVED", d, err)
	}
	if !hasReasonDetail(d, risk.ReasonPreApproved, second.String()) {
		t.Fatalf("release reasons = %+v, want the pre-approval of case %s", d.Reasons, second)
	}

	// A preApprovalId never approves a different movement.
	first := cases[0]
	other := envelope(t, events.ScreeningRequested, events.ScreeningRequest{
		Amount: dec("8400"), Debit: payer, Credit: payee, PreApprovalID: &first})
	if d, err := svc.Screen(ctx, other); err != nil || d.Decision == string(risk.Approved) {
		t.Fatalf("different amount with preApprovalId = %+v (%v), want held", d, err)
	}
}

func TestSplitPaymentIsScreenedAndPreApprovedAsAWhole(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	recent := svc.now().Add(-48 * time.Hour)
	payer := &events.ScreeningParty{AccountID: 10, UserID: 1, AccountOpenedAt: recent, Balance: dec("20000")}
	shopA := events.ScreeningParty{AccountID: 20, UserID: 2, AccountOpenedAt: recent.AddDate(-1, 0, 0), Balance: dec("100")}
	shopB := events.ScreeningParty{AccountID: 30, UserID: 3, AccountOpenedAt: recent.AddDate(-1, 0, 0), Balance: dec("100")}
	splitRequest := func(a, b string, preApproval *uuid.UUID) events.Envelope {
		return envelope(t, events.ScreeningRequested, events.ScreeningRequest{
			Amount: dec(a).Add(dec(b)), Debit: payer, PreApprovalID: preApproval,
			Credits: []events.ScreeningCredit{{ScreeningParty: shopA, Amount: dec(a)}, {ScreeningParty: shopB, Amount: dec(b)}}})
	}

	held, err := svc.Screen(ctx, splitRequest("5000", "3500", nil))
	if err != nil || held.Decision != string(risk.Review) {
		t.Fatalf("split = %+v (%v), want REVIEW", held, err)
	}
	stored, err := svc.GetScreening(ctx, held.ScreeningID)
	if err != nil || len(stored.Credits) != 2 || stored.CreditAccountID != nil {
		t.Fatalf("stored screening = %+v (%v), want two credits and no single credit", stored, err)
	}
	if _, err := svc.DecideReview(ctx, held.ScreeningID, true, "backoffice", ""); err != nil {
		t.Fatal(err)
	}

	// The same total split differently is another movement: the approval does not apply.
	if d, err := svc.Screen(ctx, splitRequest("6000", "2500", &held.ScreeningID)); err != nil || d.Decision == string(risk.Approved) {
		t.Fatalf("different split = %+v (%v), want held", d, err)
	}
	// The approved split goes through, once.
	released, err := svc.Screen(ctx, splitRequest("5000", "3500", &held.ScreeningID))
	if err != nil || released.Decision != string(risk.Approved) || !hasReason(released, risk.ReasonPreApproved) {
		t.Fatalf("release = %+v (%v), want APPROVED by pre-approval", released, err)
	}
}

func hasReasonDetail(d events.ScreeningDecision, code, detail string) bool {
	for _, r := range d.Reasons {
		if r.Code == code && strings.Contains(r.Detail, detail) {
			return true
		}
	}
	return false
}

func TestVelocityCountsApprovedScreenings(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	old := svc.now().AddDate(-2, 0, 0)
	payer := &events.ScreeningParty{AccountID: 10, UserID: 1, AccountOpenedAt: old, Balance: dec("100000")}
	payee := &events.ScreeningParty{AccountID: 20, UserID: 2, AccountOpenedAt: old, Balance: dec("0")}
	own := &events.ScreeningParty{AccountID: 11, UserID: 1, AccountOpenedAt: old, Balance: dec("0")}
	if err := svc.HandleBankEvent(ctx, envelope(t, events.UserCreated, events.UserCreatedPayload{UserID: 1, CreatedAt: old})); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SubmitKYC(ctx, 1, "529.982.247-25"); err != nil {
		t.Fatal(err)
	}

	// Moves to the user's own savings do not count towards velocity.
	for range 6 {
		if _, err := svc.Screen(ctx, screeningRequest(t, "10", payer, own)); err != nil {
			t.Fatal(err)
		}
	}
	var last events.ScreeningDecision
	for range 6 {
		var err error
		if last, err = svc.Screen(ctx, screeningRequest(t, "10", payer, payee)); err != nil {
			t.Fatal(err)
		}
	}
	if !hasReason(last, risk.ReasonHighVelocity) {
		t.Fatalf("6th payment in an hour = %+v, want %s", last, risk.ReasonHighVelocity)
	}
}

func TestKYCAndCreditScore(t *testing.T) {
	svc, store := newTestService(t)
	ctx := context.Background()

	if _, err := svc.SubmitKYC(ctx, 1, "529.982.247-25"); !errors.Is(err, ErrUserNotFound) {
		t.Fatalf("unknown user: %v, want ErrUserNotFound", err)
	}
	opened := svc.now().AddDate(-1, 0, 0)
	if err := svc.HandleBankEvent(ctx, envelope(t, events.UserCreated, events.UserCreatedPayload{UserID: 1, CreatedAt: opened})); err != nil {
		t.Fatal(err)
	}
	if score, err := svc.CreditScore(ctx, 1); err != nil || score != 300 {
		t.Fatalf("score before KYC = %d (%v), want 300", score, err)
	}
	if _, err := svc.SubmitKYC(ctx, 1, "529.982.247-24"); !errors.Is(err, ErrInvalidDocument) {
		t.Fatalf("bad CPF: %v", err)
	}
	record, err := svc.SubmitKYC(ctx, 1, "529.982.247-25")
	if err != nil || record.Status != "APPROVED" || record.DocumentType != "CPF" || record.ReviewedAt == nil {
		t.Fatalf("KYC = %+v (%v)", record, err)
	}
	if _, err := svc.SubmitKYC(ctx, 1, "529.982.247-25"); !errors.Is(err, ErrKYCExists) {
		t.Fatalf("second KYC: %v, want ErrKYCExists", err)
	}

	if err := svc.HandleBankEvent(ctx, envelope(t, events.AccountOpened, events.AccountOpenedPayload{
		AccountID: 10, UserID: 1, OpenedAt: opened, Balance: dec("6000"), Version: 3,
	})); err != nil {
		t.Fatal(err)
	}
	// 400 base + 100 KYC + 200 + 100 balance tiers + 100 tenure
	if score, err := svc.CreditScore(ctx, 1); err != nil || score != 900 {
		t.Fatalf("score = %d (%v), want 900", score, err)
	}

	got := outboxTypes(t, store)
	if len(got) != 1 || got[0] != events.KYCCompleted {
		t.Fatalf("outbox = %v, want one %s", got, events.KYCCompleted)
	}
	var e events.Envelope
	rows, _ := store.Q().ClaimOutbox(ctx, 1)
	if err := json.Unmarshal(rows[0].Payload, &e); err != nil || e.EventID == uuid.Nil || e.Version != 1 {
		t.Fatalf("outbox payload is not an envelope: %s", rows[0].Payload)
	}
}

func hasReason(d events.ScreeningDecision, code string) bool {
	for _, r := range d.Reasons {
		if r.Code == code {
			return true
		}
	}
	return false
}
