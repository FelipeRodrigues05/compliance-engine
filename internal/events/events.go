// Package events defines the message contract shared with the bank: the envelope every
// message travels in, the event types, and their payloads. It mirrors the bank's
// dev.labs.nexwallet.common.messaging.EventEnvelope and EventTypes; change both together.
package events

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// CurrentVersion is the payload version of every event type below.
const CurrentVersion = 1

// Broker names. Domain events go through one topic exchange, routed by event type.
const (
	EventsExchange = "nexwallet.events"
	// ScreeningQueue receives the bank's screening requests (request/reply through the
	// default exchange; replies go to the request's reply-to queue).
	ScreeningQueue = "compliance.screening"
	// EventsQueue receives the bank's events this engine projects.
	EventsQueue = "compliance-engine.events"
	EventsDLQ   = "compliance-engine.events.dlq"
)

// Event types consumed from the bank.
const (
	UserCreated           = "user.created"
	AccountOpened         = "account.opened"
	AccountBalanceChanged = "account.balance-changed"
)

// Request/reply types of the screening call.
const (
	ScreeningRequested = "compliance.screening-requested"
	ScreeningDecided   = "compliance.screening-decided"
)

// Event types this engine publishes (routing key = event type).
const (
	KYCCompleted        = "compliance.kyc-completed"
	AMLFlagged          = "compliance.aml-flagged"
	AMLFlagReviewed     = "compliance.aml-flag-reviewed"
	TransactionHeld     = "compliance.transaction-held"
	TransactionRejected = "compliance.transaction-rejected"
	ReviewDecided       = "compliance.review-decided"
)

// Envelope is the stable shape of every message on the broker.
type Envelope struct {
	EventID       uuid.UUID       `json:"eventId"`
	EventType     string          `json:"eventType"`
	Version       int             `json:"version"`
	OccurredAt    time.Time       `json:"occurredAt"`
	CorrelationID string          `json:"correlationId"`
	CausationID   *string         `json:"causationId"`
	Payload       json.RawMessage `json:"payload"`
}

// New wraps a payload. A nil cause starts a new flow; otherwise the event joins the
// cause's flow and names it as its cause.
func New(eventType string, payload any, cause *Envelope) (Envelope, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return Envelope{}, fmt.Errorf("marshal %s payload: %w", eventType, err)
	}
	e := Envelope{
		EventID:    uuid.New(),
		EventType:  eventType,
		Version:    CurrentVersion,
		OccurredAt: time.Now().UTC(),
		Payload:    body,
	}
	if cause != nil {
		causation := cause.EventID.String()
		e.CorrelationID = cause.CorrelationID
		e.CausationID = &causation
	}
	if e.CorrelationID == "" {
		e.CorrelationID = e.EventID.String()
	}
	return e, nil
}

// Decode parses an envelope and checks it is a supported version.
func Decode(body []byte) (Envelope, error) {
	var e Envelope
	if err := json.Unmarshal(body, &e); err != nil {
		return e, fmt.Errorf("not an event envelope: %w", err)
	}
	if e.EventID == uuid.Nil || e.EventType == "" {
		return e, fmt.Errorf("envelope without eventId or eventType")
	}
	if e.Version != CurrentVersion {
		return e, fmt.Errorf("unsupported %s version %d", e.EventType, e.Version)
	}
	return e, nil
}

// DecodePayload unmarshals the envelope's payload into v.
func (e Envelope) DecodePayload(v any) error {
	if err := json.Unmarshal(e.Payload, v); err != nil {
		return fmt.Errorf("decode %s payload: %w", e.EventType, err)
	}
	return nil
}

// ─── Payloads consumed from the bank ──────────────────────────────────────────

// UserCreatedPayload is a new bank customer.
type UserCreatedPayload struct {
	UserID    int64     `json:"userId"`
	CreatedAt time.Time `json:"createdAt"`
}

// AccountOpenedPayload is a new account.
type AccountOpenedPayload struct {
	AccountID int64           `json:"accountId"`
	UserID    int64           `json:"userId"`
	OpenedAt  time.Time       `json:"openedAt"`
	Balance   decimal.Decimal `json:"balance"`
	Version   int64           `json:"version"`
}

// BalanceChangedPayload is one executed balance change.
type BalanceChangedPayload struct {
	AccountID int64     `json:"accountId"`
	UserID    int64     `json:"userId"`
	OpenedAt  time.Time `json:"accountOpenedAt"`
	// Signed: negative when money left the account.
	Amount  decimal.Decimal `json:"amount"`
	Balance decimal.Decimal `json:"balance"`
	Version int64           `json:"version"`
	// Set when the change came from processing a bank transaction.
	TransactionID *int64 `json:"transactionId"`
}

// ─── Screening request/reply ──────────────────────────────────────────────────

// ScreeningParty is one side of a movement as the bank sees it.
type ScreeningParty struct {
	AccountID       int64           `json:"accountId"`
	UserID          int64           `json:"userId"`
	AccountOpenedAt time.Time       `json:"accountOpenedAt"`
	Balance         decimal.Decimal `json:"balance"`
}

// ScreeningCredit is one recipient of a split payment and what it receives.
type ScreeningCredit struct {
	ScreeningParty
	Amount decimal.Decimal `json:"amount"`
}

// ScreeningRequest asks whether money may move. Debit, Credit or both are set; a split
// payment sets Debit and Credits instead of Credit, and the credits add up to Amount.
type ScreeningRequest struct {
	Amount  decimal.Decimal   `json:"amount"`
	Debit   *ScreeningParty   `json:"debit"`
	Credit  *ScreeningParty   `json:"credit"`
	Credits []ScreeningCredit `json:"credits,omitempty"`
	// PreApprovalID names the held case whose analyst approval the bank is executing. It is
	// used first among the pre-approvals for this exact movement, so an identical movement
	// made in the meantime cannot consume it. It never approves a different movement.
	PreApprovalID *uuid.UUID `json:"preApprovalId,omitempty"`
}

// ScreeningReason explains part of a score.
type ScreeningReason struct {
	Side   string `json:"side"`
	Code   string `json:"code"`
	Points int    `json:"points"`
	Detail string `json:"detail"`
}

// ScreeningDecision is the reply.
type ScreeningDecision struct {
	ScreeningID uuid.UUID         `json:"screeningId"`
	Score       int               `json:"score"`
	Decision    string            `json:"decision"`
	Reasons     []ScreeningReason `json:"reasons"`
}

// ─── Payloads this engine publishes ───────────────────────────────────────────

// KYCCompletedPayload reports a KYC outcome.
type KYCCompletedPayload struct {
	UserID       int64  `json:"userId"`
	Status       string `json:"status"`
	DocumentType string `json:"documentType"`
}

// AMLFlaggedPayload reports a movement held for AML review.
type AMLFlaggedPayload struct {
	FlagID        int64           `json:"flagId"`
	AccountID     int64           `json:"accountId"`
	UserID        int64           `json:"userId"`
	TransactionID *int64          `json:"transactionId"`
	Amount        decimal.Decimal `json:"amount"`
	Reason        string          `json:"reason"`
}

// AMLFlagReviewedPayload reports an analyst's verdict on a flag.
type AMLFlagReviewedPayload struct {
	FlagID     int64  `json:"flagId"`
	UserID     int64  `json:"userId"`
	Status     string `json:"status"`
	ReviewedBy string `json:"reviewedBy"`
}

// ScreeningOutcomePayload reports a movement that was held or rejected.
type ScreeningOutcomePayload struct {
	ScreeningID     uuid.UUID         `json:"screeningId"`
	DebitAccountID  *int64            `json:"debitAccountId"`
	DebitUserID     *int64            `json:"debitUserId"`
	CreditAccountID *int64            `json:"creditAccountId"`
	CreditUserID    *int64            `json:"creditUserId"`
	Amount          decimal.Decimal   `json:"amount"`
	Score           int               `json:"score"`
	Reasons         []ScreeningReason `json:"reasons"`
}

// ReviewDecidedPayload reports an analyst's verdict on a held movement.
type ReviewDecidedPayload struct {
	ScreeningID  uuid.UUID  `json:"screeningId"`
	DebitUserID  *int64     `json:"debitUserId"`
	CreditUserID *int64     `json:"creditUserId"`
	Decision     string     `json:"decision"`
	ReviewedBy   string     `json:"reviewedBy"`
	ExpiresAt    *time.Time `json:"preApprovalExpiresAt,omitempty"`
}
