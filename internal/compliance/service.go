// Package compliance is the engine's application layer: it runs KYC, screens every
// money movement of the bank, keeps the manual-review cases and AML flags, and
// projects the bank's events. Every state change and the events describing it are
// written in one database transaction (transactional outbox).
package compliance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/FelipeRodrigues05/compliance-engine/internal/creditscore"
	"github.com/FelipeRodrigues05/compliance-engine/internal/events"
	"github.com/FelipeRodrigues05/compliance-engine/internal/kyc"
	"github.com/FelipeRodrigues05/compliance-engine/internal/postgres"
	"github.com/FelipeRodrigues05/compliance-engine/internal/risk"
)

// Errors the API maps to responses.
var (
	ErrUserNotFound    = errors.New("user not found")
	ErrNotFound        = postgres.ErrNotFound
	ErrKYCExists       = postgres.ErrKYCExists
	ErrAlreadyReviewed = postgres.ErrAlreadyReviewed
	ErrInvalidDocument = kyc.ErrInvalidDocument
)

// ProjectionConsumer names this engine in processed_events.
const ProjectionConsumer = "compliance-engine.projections"

// Service is safe for concurrent use.
type Service struct {
	store          *postgres.Store
	policy         risk.Policy
	preApprovalTTL time.Duration
	log            *slog.Logger
	now            func() time.Time
}

// NewService wires the service. preApprovalTTL is how long an analyst's approval of a
// held movement waits for the customer to retry it.
func NewService(store *postgres.Store, policy risk.Policy, preApprovalTTL time.Duration, log *slog.Logger) *Service {
	return &Service{store: store, policy: policy, preApprovalTTL: preApprovalTTL, log: log, now: time.Now}
}

// ─── KYC and credit score ─────────────────────────────────────────────────────

// SubmitKYC validates the user's CPF/CNPJ and approves the KYC when it is valid.
func (s *Service) SubmitKYC(ctx context.Context, userID int64, document string) (postgres.KYCRecord, error) {
	if err := s.requireUser(ctx, userID); err != nil {
		return postgres.KYCRecord{}, err
	}
	docType, err := kyc.ValidateDocument(document)
	if err != nil {
		return postgres.KYCRecord{}, err
	}

	var record postgres.KYCRecord
	err = s.store.InTx(ctx, func(q *postgres.Queries) error {
		reviewedAt := s.now().UTC()
		record, err = q.InsertKYC(ctx, userID, "APPROVED", string(docType), &reviewedAt)
		if err != nil {
			return err
		}
		return enqueue(ctx, q, events.KYCCompleted, events.KYCCompletedPayload{
			UserID: userID, Status: record.Status, DocumentType: record.DocumentType,
		}, nil)
	})
	if err != nil {
		return record, err
	}
	s.log.InfoContext(ctx, "KYC approved", "userId", userID, "documentType", docType, "document", kyc.Mask(document))
	return record, nil
}

// GetKYC returns the user's KYC or ErrNotFound.
func (s *Service) GetKYC(ctx context.Context, userID int64) (postgres.KYCRecord, error) {
	return s.store.Q().GetKYC(ctx, userID)
}

// CreditScore is the 300-1000 score of a known user.
func (s *Service) CreditScore(ctx context.Context, userID int64) (int, error) {
	if err := s.requireUser(ctx, userID); err != nil {
		return 0, err
	}
	q := s.store.Q()
	record, err := q.GetKYC(ctx, userID)
	if err != nil && !errors.Is(err, postgres.ErrNotFound) {
		return 0, err
	}
	accounts, err := q.ListAccounts(ctx, userID)
	if err != nil {
		return 0, err
	}
	scored := make([]creditscore.Account, len(accounts))
	for i, a := range accounts {
		scored[i] = creditscore.Account{Balance: a.Balance, OpenedAt: a.OpenedAt}
	}
	return creditscore.Calculate(record.Status == "APPROVED", scored, s.now()), nil
}

func (s *Service) requireUser(ctx context.Context, userID int64) error {
	exists, err := s.store.Q().UserExists(ctx, userID)
	if err != nil {
		return err
	}
	if !exists {
		return ErrUserNotFound
	}
	return nil
}

// ─── Screening ────────────────────────────────────────────────────────────────

// Screen decides whether a movement may happen. A redelivered request (same eventId)
// gets the decision already stored, never a second one.
func (s *Service) Screen(ctx context.Context, request events.Envelope) (events.ScreeningDecision, error) {
	if stored, err := s.store.Q().GetScreening(ctx, request.EventID); err == nil {
		return decisionOf(stored)
	} else if !errors.Is(err, postgres.ErrNotFound) {
		return events.ScreeningDecision{}, err
	}

	var req events.ScreeningRequest
	if err := request.DecodePayload(&req); err != nil {
		return events.ScreeningDecision{}, err
	}
	now := s.now()
	movement, err := s.movementOf(ctx, req, now)
	if err != nil {
		return events.ScreeningDecision{}, err
	}
	if err := movement.Validate(); err != nil {
		return events.ScreeningDecision{}, fmt.Errorf("invalid screening request %s: %w", request.EventID, err)
	}
	assessment := s.policy.Assess(movement)

	reasons, err := json.Marshal(assessment.Reasons)
	if err != nil {
		return events.ScreeningDecision{}, err
	}
	screening := postgres.Screening{
		ID:            request.EventID,
		CorrelationID: request.CorrelationID,
		Amount:        req.Amount,
		Score:         assessment.Score,
		Reasons:       reasons,
		// The velocity rules compare against the same clock.
		CreatedAt: now,
	}
	if req.Debit != nil {
		screening.DebitAccountID, screening.DebitUserID = &req.Debit.AccountID, &req.Debit.UserID
	}
	if req.Credit != nil {
		screening.CreditAccountID, screening.CreditUserID = &req.Credit.AccountID, &req.Credit.UserID
	}
	for _, c := range req.Credits {
		screening.Credits = append(screening.Credits,
			postgres.CreditLeg{AccountID: c.AccountID, UserID: c.UserID, Amount: c.Amount})
	}

	err = s.store.InTx(ctx, func(q *postgres.Queries) error {
		decision := assessment.Decision
		var preApproval uuid.UUID
		if decision != risk.Approved {
			// An analyst already approved this exact movement: let it through once. When the
			// bank names the case it is executing, that case's approval is used first.
			id, err := q.LockPreApproval(ctx, screening.DebitAccountID, screening.CreditAccountID, req.Amount, now,
				req.PreApprovalID, postgres.CreditsFingerprint(screening.Credits))
			switch {
			case err == nil:
				preApproval, decision = id, risk.Approved
				screening.Reasons, err = json.Marshal(append(assessment.Reasons, risk.Reason{
					Side: risk.SideBoth, Code: risk.ReasonPreApproved,
					Detail: "approved by an analyst in case " + id.String(),
				}))
				if err != nil {
					return err
				}
			case !errors.Is(err, postgres.ErrNotFound):
				return err
			}
		}
		screening.Decision = string(decision)

		stored, err := q.InsertScreening(ctx, screening)
		if err != nil {
			return err
		}
		screening = stored
		if preApproval != uuid.Nil {
			if err := q.ConsumePreApproval(ctx, preApproval, screening.ID); err != nil {
				return err
			}
		}

		var outcome string
		switch decision {
		case risk.Review:
			outcome = events.TransactionHeld
		case risk.Rejected:
			outcome = events.TransactionRejected
		default:
			return nil
		}
		return enqueue(ctx, q, outcome, events.ScreeningOutcomePayload{
			ScreeningID:     screening.ID,
			DebitAccountID:  screening.DebitAccountID,
			DebitUserID:     screening.DebitUserID,
			CreditAccountID: screening.CreditAccountID,
			CreditUserID:    screening.CreditUserID,
			Amount:          screening.Amount,
			Score:           screening.Score,
			Reasons:         toEventReasons(assessment.Reasons),
		}, &request)
	})
	if errors.Is(err, postgres.ErrDuplicate) {
		// The same request was decided concurrently (a redelivery raced the first copy).
		stored, getErr := s.store.Q().GetScreening(ctx, request.EventID)
		if getErr != nil {
			return events.ScreeningDecision{}, getErr
		}
		return decisionOf(stored)
	}
	if err != nil {
		return events.ScreeningDecision{}, err
	}

	s.log.InfoContext(ctx, "movement screened",
		"screeningId", screening.ID, "correlationId", request.CorrelationID,
		"amount", screening.Amount.StringFixed(2), "score", screening.Score, "decision", screening.Decision)
	return decisionOf(screening)
}

func (s *Service) movementOf(ctx context.Context, req events.ScreeningRequest, now time.Time) (risk.Movement, error) {
	m := risk.Movement{Amount: req.Amount, At: now}
	var err error
	if req.Debit != nil {
		if m.Debit, err = s.partyOf(ctx, *req.Debit, now); err != nil {
			return m, err
		}
	}
	if req.Credit != nil {
		if m.Credit, err = s.partyOf(ctx, *req.Credit, now); err != nil {
			return m, err
		}
	}
	for _, c := range req.Credits {
		party, err := s.partyOf(ctx, c.ScreeningParty, now)
		if err != nil {
			return m, err
		}
		m.Credits = append(m.Credits, risk.CreditLeg{Party: *party, Amount: c.Amount})
	}
	return m, nil
}

func (s *Service) partyOf(ctx context.Context, p events.ScreeningParty, now time.Time) (*risk.Party, error) {
	local := now.In(s.policy.Location)
	startOfDay := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, s.policy.Location)
	r, err := s.store.Q().LoadUserRisk(ctx, p.UserID, now, startOfDay)
	if err != nil {
		return nil, fmt.Errorf("load history of user %d: %w", p.UserID, err)
	}
	return &risk.Party{
		AccountID:        p.AccountID,
		UserID:           p.UserID,
		AccountOpenedAt:  p.AccountOpenedAt,
		Balance:          p.Balance,
		KYCApproved:      r.KYCApproved,
		PendingAMLFlags:  r.PendingAMLFlags,
		ReportedAMLFlags: r.ReportedAMLFlags,
		History: risk.History{
			DebitCount90d:   r.DebitCount90d,
			DebitTotal90d:   r.DebitTotal90d,
			DebitsLastHour:  r.DebitsLastHour,
			DebitTotalToday: r.DebitTotalToday,
		},
	}, nil
}

func decisionOf(s postgres.Screening) (events.ScreeningDecision, error) {
	var reasons []events.ScreeningReason
	if err := json.Unmarshal(s.Reasons, &reasons); err != nil {
		return events.ScreeningDecision{}, fmt.Errorf("stored reasons of screening %s: %w", s.ID, err)
	}
	return events.ScreeningDecision{ScreeningID: s.ID, Score: s.Score, Decision: s.Decision, Reasons: reasons}, nil
}

func toEventReasons(reasons []risk.Reason) []events.ScreeningReason {
	out := make([]events.ScreeningReason, len(reasons))
	for i, r := range reasons {
		out[i] = events.ScreeningReason{Side: string(r.Side), Code: r.Code, Points: r.Points, Detail: r.Detail}
	}
	return out
}

// ─── Manual review ────────────────────────────────────────────────────────────

// GetScreening returns one screening or ErrNotFound.
func (s *Service) GetScreening(ctx context.Context, id uuid.UUID) (postgres.Screening, error) {
	return s.store.Q().GetScreening(ctx, id)
}

// PendingReviews lists open cases, oldest first.
func (s *Service) PendingReviews(ctx context.Context, limit int) ([]postgres.Screening, error) {
	return s.store.Q().ListPendingReviews(ctx, limit)
}

// DecideReview closes a case. Approving it lets the same movement through once within the
// pre-approval window: the bank executes the request it kept for the case and names it as
// preApprovalId (a customer's retry of the same movement also matches).
func (s *Service) DecideReview(ctx context.Context, id uuid.UUID, approve bool, reviewer, note string) (postgres.Screening, error) {
	status := "REJECTED"
	if approve {
		status = "APPROVED"
	}
	var decided postgres.Screening
	err := s.store.InTx(ctx, func(q *postgres.Queries) error {
		var err error
		decided, err = q.DecideReview(ctx, id, status, reviewer, note)
		if err != nil {
			return err
		}
		// A split payment's pre-approval matches its recipients too.
		if decided.Credits, err = q.ScreeningCredits(ctx, id); err != nil {
			return err
		}
		payload := events.ReviewDecidedPayload{
			ScreeningID: id, DebitUserID: decided.DebitUserID, CreditUserID: decided.CreditUserID,
			Decision: status, ReviewedBy: reviewer,
		}
		if approve {
			expires := s.now().Add(s.preApprovalTTL).UTC()
			if err := q.InsertPreApproval(ctx, decided, expires); err != nil {
				return err
			}
			payload.ExpiresAt = &expires
		}
		return enqueue(ctx, q, events.ReviewDecided, payload, nil)
	})
	if err != nil {
		return decided, err
	}
	s.log.InfoContext(ctx, "review decided", "screeningId", id, "decision", status, "reviewer", reviewer)
	return decided, nil
}

// ─── AML flags ────────────────────────────────────────────────────────────────

// AMLFlags lists flags in a status.
func (s *Service) AMLFlags(ctx context.Context, status string, limit int) ([]postgres.AMLFlag, error) {
	return s.store.Q().ListAMLFlags(ctx, status, limit)
}

// ReviewAMLFlag clears a flag or reports it to COAF.
func (s *Service) ReviewAMLFlag(ctx context.Context, id int64, report bool, reviewer string) (postgres.AMLFlag, error) {
	status := "CLEARED"
	if report {
		status = "REPORTED"
	}
	var flag postgres.AMLFlag
	err := s.store.InTx(ctx, func(q *postgres.Queries) error {
		var err error
		if flag, err = q.ReviewAMLFlag(ctx, id, status, reviewer); err != nil {
			return err
		}
		return enqueue(ctx, q, events.AMLFlagReviewed, events.AMLFlagReviewedPayload{
			FlagID: id, UserID: flag.UserID, Status: status, ReviewedBy: reviewer,
		}, nil)
	})
	return flag, err
}

// ─── Projections of the bank's events ─────────────────────────────────────────

// ErrUnsupportedEvent marks an event this engine cannot handle; retrying will not help.
var ErrUnsupportedEvent = errors.New("unsupported event")

// HandleBankEvent applies one bank event exactly once.
func (s *Service) HandleBankEvent(ctx context.Context, e events.Envelope) error {
	var apply func(context.Context, *postgres.Queries) error
	switch e.EventType {
	case events.UserCreated:
		var p events.UserCreatedPayload
		if err := e.DecodePayload(&p); err != nil {
			return errors.Join(ErrUnsupportedEvent, err)
		}
		apply = func(ctx context.Context, q *postgres.Queries) error { return q.UpsertUser(ctx, p.UserID, p.CreatedAt) }
	case events.AccountOpened:
		var p events.AccountOpenedPayload
		if err := e.DecodePayload(&p); err != nil {
			return errors.Join(ErrUnsupportedEvent, err)
		}
		apply = func(ctx context.Context, q *postgres.Queries) error {
			return q.ApplyAccountState(ctx, postgres.AccountState{
				ID: p.AccountID, UserID: p.UserID, OpenedAt: p.OpenedAt, Balance: p.Balance, Version: p.Version,
			})
		}
	case events.AccountBalanceChanged:
		var p events.BalanceChangedPayload
		if err := e.DecodePayload(&p); err != nil {
			return errors.Join(ErrUnsupportedEvent, err)
		}
		apply = func(ctx context.Context, q *postgres.Queries) error { return s.applyBalanceChange(ctx, q, e, p) }
	default:
		return fmt.Errorf("%w: %s", ErrUnsupportedEvent, e.EventType)
	}

	return s.store.InTx(ctx, func(q *postgres.Queries) error {
		first, err := q.MarkProcessed(ctx, ProjectionConsumer, e.EventID)
		if err != nil || !first {
			return err
		}
		return apply(ctx, q)
	})
}

func (s *Service) applyBalanceChange(ctx context.Context, q *postgres.Queries, e events.Envelope, p events.BalanceChangedPayload) error {
	if err := q.ApplyAccountState(ctx, postgres.AccountState{
		ID: p.AccountID, UserID: p.UserID, OpenedAt: p.OpenedAt, Balance: p.Balance, Version: p.Version,
	}); err != nil {
		return err
	}
	if _, err := q.InsertMovement(ctx, postgres.Movement{
		EventID: e.EventID, AccountID: p.AccountID, UserID: p.UserID, Amount: p.Amount,
		BalanceAfter: p.Balance, TransactionID: p.TransactionID, OccurredAt: e.OccurredAt,
	}); err != nil {
		return err
	}

	// Every executed movement at or above the COAF threshold is flagged for review,
	// whatever its screening score was.
	amount := p.Amount.Abs()
	if amount.LessThan(risk.COAFThreshold) {
		return nil
	}
	flag, created, err := q.InsertAMLFlag(ctx, postgres.AMLFlag{
		AccountID: p.AccountID, UserID: p.UserID, TransactionID: p.TransactionID, Amount: amount,
		Reason: fmt.Sprintf("Movement of R$%s reaches the COAF threshold of R$%s",
			amount.StringFixed(2), risk.COAFThreshold.StringFixed(2)),
	}, e.EventID)
	if err != nil || !created {
		return err
	}
	return enqueue(ctx, q, events.AMLFlagged, events.AMLFlaggedPayload{
		FlagID: flag.ID, AccountID: flag.AccountID, UserID: flag.UserID, TransactionID: flag.TransactionID,
		Amount: flag.Amount, Reason: flag.Reason,
	}, &e)
}

// enqueue stores an event in the outbox, in q's transaction.
func enqueue(ctx context.Context, q *postgres.Queries, eventType string, payload any, cause *events.Envelope) error {
	e, err := events.New(eventType, payload, cause)
	if err != nil {
		return err
	}
	body, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("marshal %s envelope: %w", eventType, err)
	}
	return q.EnqueueOutbox(ctx, postgres.OutboxEvent{
		ID: e.EventID, Exchange: events.EventsExchange, RoutingKey: eventType, EventType: eventType, Payload: body,
	})
}
