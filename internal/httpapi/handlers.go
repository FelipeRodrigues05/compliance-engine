package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/FelipeRodrigues05/compliance-engine/internal/compliance"
)

const (
	maxBodyBytes = 1 << 20
	defaultLimit = 100
	maxLimit     = 500
)

type handlers struct {
	svc Service
	log *slog.Logger
}

type kycSubmitRequest struct {
	UserID   *int64 `json:"userId"`
	Document string `json:"document"`
}

func (h *handlers) submitKYC(w http.ResponseWriter, r *http.Request) {
	var body kycSubmitRequest
	if !decodeBody(w, r, &body) {
		return
	}
	if body.UserID == nil || body.Document == "" {
		writeError(w, r, http.StatusBadRequest, "userId and document are required")
		return
	}
	if !canSeeUser(principalFrom(r.Context()), *body.UserID) {
		writeError(w, r, http.StatusForbidden, "Cannot submit KYC for another user")
		return
	}
	record, err := h.svc.SubmitKYC(r.Context(), *body.UserID, body.Document)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, record)
}

func (h *handlers) getKYC(w http.ResponseWriter, r *http.Request) {
	userID, ok := pathInt(w, r, "userId")
	if !ok {
		return
	}
	if !canSeeUser(principalFrom(r.Context()), userID) {
		writeError(w, r, http.StatusForbidden, "Cannot read another user's KYC")
		return
	}
	record, err := h.svc.GetKYC(r.Context(), userID)
	if errors.Is(err, compliance.ErrNotFound) {
		writeError(w, r, http.StatusNotFound, "KYC not found for user")
		return
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, record)
}

func (h *handlers) creditScore(w http.ResponseWriter, r *http.Request) {
	userID, ok := pathInt(w, r, "userId")
	if !ok {
		return
	}
	if !canSeeUser(principalFrom(r.Context()), userID) {
		writeError(w, r, http.StatusForbidden, "Cannot read another user's credit score")
		return
	}
	score, err := h.svc.CreditScore(r.Context(), userID)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"score": score})
}

func (h *handlers) listAMLFlags(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	switch status {
	case "":
		status = "PENDING_REVIEW"
	case "PENDING_REVIEW", "CLEARED", "REPORTED":
	default:
		writeError(w, r, http.StatusBadRequest, "status must be PENDING_REVIEW, CLEARED or REPORTED")
		return
	}
	limit, ok := queryLimit(w, r)
	if !ok {
		return
	}
	flags, err := h.svc.AMLFlags(r.Context(), status, limit)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, flags)
}

func (h *handlers) reviewAMLFlag(report bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathInt(w, r, "flagId")
		if !ok {
			return
		}
		if _, err := h.svc.ReviewAMLFlag(r.Context(), id, report, principalFrom(r.Context()).Subject); err != nil {
			if errors.Is(err, compliance.ErrNotFound) {
				writeError(w, r, http.StatusNotFound, "AML flag not found")
				return
			}
			h.fail(w, r, err)
			return
		}
		w.WriteHeader(http.StatusOK)
	}
}

func (h *handlers) listReviews(w http.ResponseWriter, r *http.Request) {
	limit, ok := queryLimit(w, r)
	if !ok {
		return
	}
	cases, err := h.svc.PendingReviews(r.Context(), limit)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, cases)
}

func (h *handlers) getScreening(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r, "id")
	if !ok {
		return
	}
	s, err := h.svc.GetScreening(r.Context(), id)
	if errors.Is(err, compliance.ErrNotFound) {
		writeError(w, r, http.StatusNotFound, "Screening not found")
		return
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, s)
}

type reviewRequest struct {
	Note string `json:"note"`
}

func (h *handlers) decideReview(approve bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathUUID(w, r, "id")
		if !ok {
			return
		}
		var body reviewRequest
		if r.ContentLength != 0 && !decodeBody(w, r, &body) {
			return
		}
		if len(body.Note) > 500 {
			writeError(w, r, http.StatusBadRequest, "note is limited to 500 characters")
			return
		}
		s, err := h.svc.DecideReview(r.Context(), id, approve, principalFrom(r.Context()).Subject, body.Note)
		if errors.Is(err, compliance.ErrNotFound) {
			writeError(w, r, http.StatusNotFound, "Review case not found")
			return
		}
		if err != nil {
			h.fail(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, s)
	}
}

// fail maps service errors to responses; anything unexpected is a logged 500.
func (h *handlers) fail(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, compliance.ErrUserNotFound):
		writeError(w, r, http.StatusNotFound, "User not found")
	case errors.Is(err, compliance.ErrInvalidDocument):
		writeError(w, r, http.StatusBadRequest, "Invalid CPF/CNPJ format")
	case errors.Is(err, compliance.ErrKYCExists):
		writeError(w, r, http.StatusConflict, "KYC already submitted for this user")
	case errors.Is(err, compliance.ErrAlreadyReviewed):
		writeError(w, r, http.StatusConflict, "Already reviewed")
	case errors.Is(err, compliance.ErrNotFound):
		writeError(w, r, http.StatusNotFound, "Not found")
	default:
		h.log.ErrorContext(r.Context(), "request failed", "method", r.Method, "path", r.URL.Path, "error", err)
		writeError(w, r, http.StatusInternalServerError, "internal error")
	}
}

// errorResponse has the bank's ErrorResponseDTO shape, so clients parse one format.
type errorResponse struct {
	Status    int       `json:"status"`
	Error     string    `json:"error"`
	Message   string    `json:"message"`
	Path      string    `json:"path"`
	Timestamp time.Time `json:"timestamp"`
}

func writeError(w http.ResponseWriter, r *http.Request, status int, message string) {
	writeJSON(w, status, errorResponse{
		Status: status, Error: http.StatusText(status), Message: message,
		Path: r.URL.Path, Timestamp: time.Now().UTC(),
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, r, http.StatusBadRequest, "malformed JSON body")
		return false
	}
	return true
}

func pathInt(w http.ResponseWriter, r *http.Request, name string) (int64, bool) {
	v, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	if err != nil || v <= 0 {
		writeError(w, r, http.StatusBadRequest, name+" must be a positive integer")
		return 0, false
	}
	return v, true
}

func pathUUID(w http.ResponseWriter, r *http.Request, name string) (uuid.UUID, bool) {
	v, err := uuid.Parse(r.PathValue(name))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, name+" must be a UUID")
		return uuid.Nil, false
	}
	return v, true
}

func queryLimit(w http.ResponseWriter, r *http.Request) (int, bool) {
	raw := r.URL.Query().Get("limit")
	if raw == "" {
		return defaultLimit, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > maxLimit {
		writeError(w, r, http.StatusBadRequest, "limit must be between 1 and 500")
		return 0, false
	}
	return n, true
}
