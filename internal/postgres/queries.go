package postgres

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"
)

// ─── Projections of the bank ──────────────────────────────────────────────────

// UpsertUser records a bank user.
func (q *Queries) UpsertUser(ctx context.Context, id int64, createdAt time.Time) error {
	_, err := q.db.Exec(ctx, `INSERT INTO users (id, created_at) VALUES ($1, $2) ON CONFLICT (id) DO NOTHING`, id, createdAt)
	return err
}

// UserExists reports whether the bank told us about this user.
func (q *Queries) UserExists(ctx context.Context, id int64) (bool, error) {
	var exists bool
	err := q.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE id = $1)`, id).Scan(&exists)
	return exists, err
}

// AccountState is the bank's view of one account at a version.
type AccountState struct {
	ID       int64
	UserID   int64
	OpenedAt time.Time
	Balance  decimal.Decimal
	Version  int64
}

// ApplyAccountState stores the account unless a newer version is already stored.
func (q *Queries) ApplyAccountState(ctx context.Context, a AccountState) error {
	_, err := q.db.Exec(ctx, `
		INSERT INTO accounts (id, user_id, opened_at, balance, version)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (id) DO UPDATE
		   SET balance = EXCLUDED.balance, version = EXCLUDED.version
		 WHERE accounts.version < EXCLUDED.version`,
		a.ID, a.UserID, a.OpenedAt, a.Balance, a.Version)
	return err
}

// ListAccounts returns every account of a user.
func (q *Queries) ListAccounts(ctx context.Context, userID int64) ([]AccountState, error) {
	rows, err := q.db.Query(ctx, `
		SELECT id, user_id, opened_at, balance, version FROM accounts WHERE user_id = $1 ORDER BY id`, userID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (AccountState, error) {
		var a AccountState
		err := r.Scan(&a.ID, &a.UserID, &a.OpenedAt, &a.Balance, &a.Version)
		return a, err
	})
}

// Movement is one executed balance change.
type Movement struct {
	EventID       uuid.UUID
	AccountID     int64
	UserID        int64
	Amount        decimal.Decimal // signed
	BalanceAfter  decimal.Decimal
	TransactionID *int64
	OccurredAt    time.Time
}

// InsertMovement stores a movement once; it reports false for a duplicate event.
func (q *Queries) InsertMovement(ctx context.Context, m Movement) (bool, error) {
	tag, err := q.db.Exec(ctx, `
		INSERT INTO account_movements (event_id, account_id, user_id, amount, balance_after, transaction_id, occurred_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (event_id) DO NOTHING`,
		m.EventID, m.AccountID, m.UserID, m.Amount, m.BalanceAfter, m.TransactionID, m.OccurredAt)
	return tag.RowsAffected() == 1, err
}

// ─── Risk inputs ──────────────────────────────────────────────────────────────

// UserRisk is what the risk rules need to know about a user beyond the movement.
type UserRisk struct {
	KYCApproved      bool
	PendingAMLFlags  int
	ReportedAMLFlags int
	DebitCount90d    int
	DebitTotal90d    decimal.Decimal
	DebitsLastHour   int
	DebitTotalToday  decimal.Decimal
}

// LoadUserRisk reads a user's KYC, AML record and outgoing history in one round trip.
// Debits come from executed movements; last-hour and today figures come from approved
// screenings, which already include movements the bank is still executing.
func (q *Queries) LoadUserRisk(ctx context.Context, userID int64, now, startOfDay time.Time) (UserRisk, error) {
	var r UserRisk
	err := q.db.QueryRow(ctx, `
		SELECT
		  EXISTS (SELECT 1 FROM kyc_records WHERE user_id = $1 AND status = 'APPROVED'),
		  (SELECT count(*) FROM aml_flags WHERE user_id = $1 AND status = 'PENDING_REVIEW'),
		  (SELECT count(*) FROM aml_flags WHERE user_id = $1 AND status = 'REPORTED'),
		  m.cnt, m.total,
		  s.last_hour, s.today
		FROM
		  (SELECT count(*) AS cnt, coalesce(-sum(amount), 0) AS total
		     FROM account_movements
		    WHERE user_id = $1 AND amount < 0 AND occurred_at >= $2::timestamptz - interval '90 days') m,
		  (SELECT count(*) FILTER (WHERE created_at >= $2::timestamptz - interval '1 hour') AS last_hour,
		          coalesce(sum(amount) FILTER (WHERE created_at >= $3), 0) AS today
		     FROM screenings
		    WHERE debit_user_id = $1 AND decision = 'APPROVED'
		      AND credit_user_id IS DISTINCT FROM debit_user_id
		      AND created_at >= least($3, $2::timestamptz - interval '1 hour')) s`,
		userID, now, startOfDay,
	).Scan(&r.KYCApproved, &r.PendingAMLFlags, &r.ReportedAMLFlags,
		&r.DebitCount90d, &r.DebitTotal90d, &r.DebitsLastHour, &r.DebitTotalToday)
	return r, err
}

// ─── KYC ──────────────────────────────────────────────────────────────────────

// ErrKYCExists is returned when the user already submitted KYC.
var ErrKYCExists = errors.New("KYC already submitted for this user")

// KYCRecord is a user's KYC outcome.
type KYCRecord struct {
	UserID          int64      `json:"userId"`
	Status          string     `json:"status"`
	DocumentType    string     `json:"documentType"`
	SubmittedAt     time.Time  `json:"submittedAt"`
	ReviewedAt      *time.Time `json:"reviewedAt"`
	RejectionReason *string    `json:"rejectionReason,omitempty"`
}

const kycColumns = `user_id, status, document_type, submitted_at, reviewed_at, rejection_reason`

func scanKYC(row pgx.Row) (KYCRecord, error) {
	var k KYCRecord
	err := row.Scan(&k.UserID, &k.Status, &k.DocumentType, &k.SubmittedAt, &k.ReviewedAt, &k.RejectionReason)
	if errors.Is(err, pgx.ErrNoRows) {
		return k, ErrNotFound
	}
	return k, err
}

// InsertKYC stores the outcome of a user's KYC.
func (q *Queries) InsertKYC(ctx context.Context, userID int64, status, documentType string, reviewedAt *time.Time) (KYCRecord, error) {
	k, err := scanKYC(q.db.QueryRow(ctx, `
		INSERT INTO kyc_records (user_id, status, document_type, reviewed_at)
		VALUES ($1, $2, $3, $4)
		RETURNING `+kycColumns, userID, status, documentType, reviewedAt))
	if isUniqueViolation(err) {
		return k, ErrKYCExists
	}
	return k, err
}

// GetKYC returns the user's KYC record or ErrNotFound.
func (q *Queries) GetKYC(ctx context.Context, userID int64) (KYCRecord, error) {
	return scanKYC(q.db.QueryRow(ctx, `SELECT `+kycColumns+` FROM kyc_records WHERE user_id = $1`, userID))
}

// ─── AML flags ────────────────────────────────────────────────────────────────

// AMLFlag is a movement held for anti-money-laundering review.
type AMLFlag struct {
	ID            int64           `json:"id"`
	AccountID     int64           `json:"accountId"`
	UserID        int64           `json:"userId"`
	TransactionID *int64          `json:"transactionId"`
	Reason        string          `json:"reason"`
	Amount        decimal.Decimal `json:"amount"`
	Status        string          `json:"status"`
	CreatedAt     time.Time       `json:"createdAt"`
	ReviewedAt    *time.Time      `json:"reviewedAt"`
	ReviewedBy    *string         `json:"reviewedBy"`
}

const amlColumns = `id, account_id, user_id, transaction_id, reason, amount, status, created_at, reviewed_at, reviewed_by`

func scanAML(row pgx.Row) (AMLFlag, error) {
	var f AMLFlag
	err := row.Scan(&f.ID, &f.AccountID, &f.UserID, &f.TransactionID, &f.Reason, &f.Amount, &f.Status,
		&f.CreatedAt, &f.ReviewedAt, &f.ReviewedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return f, ErrNotFound
	}
	return f, err
}

// InsertAMLFlag raises a flag for a movement; ok is false if that movement already has one.
func (q *Queries) InsertAMLFlag(ctx context.Context, f AMLFlag, movementEventID uuid.UUID) (flag AMLFlag, ok bool, err error) {
	flag, err = scanAML(q.db.QueryRow(ctx, `
		INSERT INTO aml_flags (account_id, user_id, transaction_id, movement_event_id, reason, amount, status)
		VALUES ($1, $2, $3, $4, $5, $6, 'PENDING_REVIEW')
		ON CONFLICT (movement_event_id) DO NOTHING
		RETURNING `+amlColumns,
		f.AccountID, f.UserID, f.TransactionID, movementEventID, f.Reason, f.Amount))
	if errors.Is(err, ErrNotFound) {
		return flag, false, nil
	}
	return flag, err == nil, err
}

// ListAMLFlags returns flags in a status, oldest first.
func (q *Queries) ListAMLFlags(ctx context.Context, status string, limit int) ([]AMLFlag, error) {
	rows, err := q.db.Query(ctx, `
		SELECT `+amlColumns+` FROM aml_flags WHERE status = $1 ORDER BY created_at, id LIMIT $2`, status, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (AMLFlag, error) { return scanAML(r) })
}

// ErrAlreadyReviewed is returned when a flag or case was already decided.
var ErrAlreadyReviewed = errors.New("already reviewed")

// ReviewAMLFlag moves a pending flag to CLEARED or REPORTED.
func (q *Queries) ReviewAMLFlag(ctx context.Context, id int64, status, reviewer string) (AMLFlag, error) {
	f, err := scanAML(q.db.QueryRow(ctx, `
		UPDATE aml_flags SET status = $2, reviewed_at = now(), reviewed_by = $3
		 WHERE id = $1 AND status = 'PENDING_REVIEW'
		RETURNING `+amlColumns, id, status, reviewer))
	if errors.Is(err, ErrNotFound) {
		var exists bool
		if err := q.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM aml_flags WHERE id = $1)`, id).Scan(&exists); err != nil {
			return f, err
		}
		if exists {
			return f, ErrAlreadyReviewed
		}
	}
	return f, err
}

// ─── Screenings and manual review ─────────────────────────────────────────────

// Screening is one decision on a movement, and for REVIEW decisions the analyst's case.
type Screening struct {
	ID              uuid.UUID       `json:"id"`
	CorrelationID   string          `json:"correlationId"`
	DebitAccountID  *int64          `json:"debitAccountId"`
	DebitUserID     *int64          `json:"debitUserId"`
	CreditAccountID *int64          `json:"creditAccountId"`
	CreditUserID    *int64          `json:"creditUserId"`
	Amount          decimal.Decimal `json:"amount"`
	Score           int             `json:"score"`
	Decision        string          `json:"decision"`
	Reasons         json.RawMessage `json:"reasons"`
	ReviewStatus    *string         `json:"reviewStatus"`
	ReviewedAt      *time.Time      `json:"reviewedAt"`
	ReviewedBy      *string         `json:"reviewedBy"`
	ReviewNote      *string         `json:"reviewNote"`
	CreatedAt       time.Time       `json:"createdAt"`
	// Recipients of a split payment; empty otherwise.
	Credits []CreditLeg `json:"credits,omitempty"`
}

// CreditLeg is one recipient of a split payment.
type CreditLeg struct {
	AccountID int64           `json:"accountId"`
	UserID    int64           `json:"userId"`
	Amount    decimal.Decimal `json:"amount"`
}

// CreditsFingerprint identifies a split's recipients and amounts for pre-approval matching:
// "accountId=amount" sorted by account and joined by ';'. Nil when there are none.
func CreditsFingerprint(credits []CreditLeg) *string {
	if len(credits) == 0 {
		return nil
	}
	sorted := slices.Clone(credits)
	slices.SortFunc(sorted, func(a, b CreditLeg) int { return cmp.Compare(a.AccountID, b.AccountID) })
	parts := make([]string, len(sorted))
	for i, c := range sorted {
		parts[i] = fmt.Sprintf("%d=%s", c.AccountID, c.Amount.StringFixed(2))
	}
	fingerprint := strings.Join(parts, ";")
	return &fingerprint
}

// ScreeningCredits returns the recipients of a split screening, by account.
func (q *Queries) ScreeningCredits(ctx context.Context, screeningID uuid.UUID) ([]CreditLeg, error) {
	rows, err := q.db.Query(ctx, `
		SELECT account_id, user_id, amount FROM screening_credits
		 WHERE screening_id = $1 ORDER BY account_id`, screeningID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (CreditLeg, error) {
		var c CreditLeg
		err := r.Scan(&c.AccountID, &c.UserID, &c.Amount)
		return c, err
	})
}

func (q *Queries) withCredits(ctx context.Context, s Screening, err error) (Screening, error) {
	if err != nil {
		return s, err
	}
	s.Credits, err = q.ScreeningCredits(ctx, s.ID)
	return s, err
}

const screeningColumns = `id, coalesce(correlation_id, ''), debit_account_id, debit_user_id, credit_account_id,
	credit_user_id, amount, score, decision, reasons, review_status, reviewed_at, reviewed_by, review_note, created_at`

func scanScreening(row pgx.Row) (Screening, error) {
	var s Screening
	err := row.Scan(&s.ID, &s.CorrelationID, &s.DebitAccountID, &s.DebitUserID, &s.CreditAccountID,
		&s.CreditUserID, &s.Amount, &s.Score, &s.Decision, &s.Reasons, &s.ReviewStatus, &s.ReviewedAt,
		&s.ReviewedBy, &s.ReviewNote, &s.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, ErrNotFound
	}
	return s, err
}

// GetScreening returns a screening or ErrNotFound.
func (q *Queries) GetScreening(ctx context.Context, id uuid.UUID) (Screening, error) {
	s, err := scanScreening(q.db.QueryRow(ctx, `SELECT `+screeningColumns+` FROM screenings WHERE id = $1`, id))
	return q.withCredits(ctx, s, err)
}

// InsertScreening stores a decision made at s.CreatedAt. A REVIEW decision opens a
// pending case.
func (q *Queries) InsertScreening(ctx context.Context, s Screening) (Screening, error) {
	var reviewStatus *string
	if s.Decision == "REVIEW" {
		pending := "PENDING"
		reviewStatus = &pending
	}
	stored, err := scanScreening(q.db.QueryRow(ctx, `
		INSERT INTO screenings (id, correlation_id, debit_account_id, debit_user_id, credit_account_id,
		                        credit_user_id, amount, score, decision, reasons, review_status, created_at)
		VALUES ($1, nullif($2, ''), $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		RETURNING `+screeningColumns,
		s.ID, s.CorrelationID, s.DebitAccountID, s.DebitUserID, s.CreditAccountID, s.CreditUserID,
		s.Amount, s.Score, s.Decision, s.Reasons, reviewStatus, s.CreatedAt))
	if isUniqueViolation(err) {
		return stored, ErrDuplicate
	}
	if err != nil {
		return stored, err
	}
	for _, c := range s.Credits {
		if _, err := q.db.Exec(ctx, `
			INSERT INTO screening_credits (screening_id, account_id, user_id, amount) VALUES ($1, $2, $3, $4)`,
			stored.ID, c.AccountID, c.UserID, c.Amount); err != nil {
			return stored, err
		}
	}
	stored.Credits = s.Credits
	return stored, nil
}

// ErrDuplicate is returned when a row with the same id was stored concurrently.
var ErrDuplicate = errors.New("duplicate")

// ListPendingReviews returns open cases, oldest first.
func (q *Queries) ListPendingReviews(ctx context.Context, limit int) ([]Screening, error) {
	rows, err := q.db.Query(ctx, `
		SELECT `+screeningColumns+` FROM screenings
		 WHERE review_status = 'PENDING' ORDER BY created_at LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	cases, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Screening, error) { return scanScreening(r) })
	if err != nil {
		return nil, err
	}
	for i := range cases {
		if cases[i], err = q.withCredits(ctx, cases[i], nil); err != nil {
			return nil, err
		}
	}
	return cases, nil
}

// DecideReview closes a pending case as APPROVED or REJECTED.
func (q *Queries) DecideReview(ctx context.Context, id uuid.UUID, status, reviewer, note string) (Screening, error) {
	s, err := scanScreening(q.db.QueryRow(ctx, `
		UPDATE screenings
		   SET review_status = $2, reviewed_at = now(), reviewed_by = $3, review_note = nullif($4, '')
		 WHERE id = $1 AND review_status = 'PENDING'
		RETURNING `+screeningColumns, id, status, reviewer, note))
	if errors.Is(err, ErrNotFound) {
		if _, getErr := q.GetScreening(ctx, id); getErr == nil {
			return s, ErrAlreadyReviewed
		}
	}
	return s, err
}

// InsertPreApproval lets the same movement through once until expiresAt. s.Credits must be
// loaded for a split payment.
func (q *Queries) InsertPreApproval(ctx context.Context, s Screening, expiresAt time.Time) error {
	_, err := q.db.Exec(ctx, `
		INSERT INTO pre_approvals (screening_id, debit_account_id, credit_account_id, amount, expires_at,
		                           credits_fingerprint)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		s.ID, s.DebitAccountID, s.CreditAccountID, s.Amount, expiresAt, CreditsFingerprint(s.Credits))
	return err
}

// LockPreApproval finds and locks an unused, unexpired pre-approval for exactly this
// movement, preferring the one of case preferred when it is given and matches. It returns
// ErrNotFound when there is none.
func (q *Queries) LockPreApproval(ctx context.Context, debitAccountID, creditAccountID *int64, amount decimal.Decimal, now time.Time, preferred *uuid.UUID, creditsFingerprint *string) (uuid.UUID, error) {
	var id uuid.UUID
	err := q.db.QueryRow(ctx, `
		SELECT screening_id FROM pre_approvals
		 WHERE consumed_at IS NULL AND expires_at > $4
		   AND debit_account_id IS NOT DISTINCT FROM $1
		   AND credit_account_id IS NOT DISTINCT FROM $2
		   AND amount = $3
		   AND credits_fingerprint IS NOT DISTINCT FROM $6
		 ORDER BY (screening_id = $5) IS TRUE DESC, expires_at
		 LIMIT 1
		 FOR UPDATE SKIP LOCKED`, debitAccountID, creditAccountID, amount, now, preferred, creditsFingerprint).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return id, ErrNotFound
	}
	return id, err
}

// ConsumePreApproval marks a locked pre-approval used by a screening.
func (q *Queries) ConsumePreApproval(ctx context.Context, preApprovalID, consumedBy uuid.UUID) error {
	_, err := q.db.Exec(ctx, `UPDATE pre_approvals SET consumed_at = now(), consumed_by = $2 WHERE screening_id = $1`,
		preApprovalID, consumedBy)
	return err
}

// ─── Outbox and idempotent consumers ──────────────────────────────────────────

// OutboxEvent is a message waiting to be sent.
type OutboxEvent struct {
	ID         uuid.UUID
	Exchange   string
	RoutingKey string
	EventType  string
	Payload    []byte
}

// EnqueueOutbox stores an event to be sent after the transaction commits.
func (q *Queries) EnqueueOutbox(ctx context.Context, e OutboxEvent) error {
	_, err := q.db.Exec(ctx, `
		INSERT INTO outbox_events (id, exchange, routing_key, event_type, payload)
		VALUES ($1, $2, $3, $4, $5)`, e.ID, e.Exchange, e.RoutingKey, e.EventType, e.Payload)
	return err
}

// ClaimOutbox locks up to limit unsent events; other relays skip them.
func (q *Queries) ClaimOutbox(ctx context.Context, limit int) ([]OutboxEvent, error) {
	rows, err := q.db.Query(ctx, `
		SELECT id, exchange, routing_key, event_type, payload::text
		  FROM outbox_events WHERE published_at IS NULL
		 ORDER BY created_at LIMIT $1 FOR UPDATE SKIP LOCKED`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (OutboxEvent, error) {
		var e OutboxEvent
		var payload string
		err := r.Scan(&e.ID, &e.Exchange, &e.RoutingKey, &e.EventType, &payload)
		e.Payload = []byte(payload)
		return e, err
	})
}

// MarkOutboxSent records delivered events.
func (q *Queries) MarkOutboxSent(ctx context.Context, ids []uuid.UUID) error {
	_, err := q.db.Exec(ctx, `UPDATE outbox_events SET published_at = now(), attempts = attempts + 1 WHERE id = ANY($1)`, ids)
	return err
}

// MarkOutboxFailed records why an event was not delivered; it stays unsent.
func (q *Queries) MarkOutboxFailed(ctx context.Context, id uuid.UUID, problem string) error {
	_, err := q.db.Exec(ctx, `UPDATE outbox_events SET attempts = attempts + 1, last_error = left($2, 1000) WHERE id = $1`, id, problem)
	return err
}

// PurgeDelivered deletes sent events and processed-event ids older than the retention.
func (q *Queries) PurgeDelivered(ctx context.Context, retention time.Duration) (int64, error) {
	cutoff := time.Now().Add(-retention)
	a, err := q.db.Exec(ctx, `DELETE FROM outbox_events WHERE published_at < $1`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("purge outbox: %w", err)
	}
	b, err := q.db.Exec(ctx, `DELETE FROM processed_events WHERE processed_at < $1`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("purge processed events: %w", err)
	}
	return a.RowsAffected() + b.RowsAffected(), nil
}

// MarkProcessed records that consumer handled the event; false means it already had.
// Call it in the handler's transaction so a failed handler leaves no record.
func (q *Queries) MarkProcessed(ctx context.Context, consumer string, eventID uuid.UUID) (bool, error) {
	tag, err := q.db.Exec(ctx, `
		INSERT INTO processed_events (consumer, event_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, consumer, eventID)
	return tag.RowsAffected() == 1, err
}

// Truncate empties every table. Tests only.
func (q *Queries) Truncate(ctx context.Context) error {
	_, err := q.db.Exec(ctx, `TRUNCATE users, accounts, account_movements, kyc_records, aml_flags,
		pre_approvals, screening_credits, screenings, outbox_events, processed_events`)
	return err
}
