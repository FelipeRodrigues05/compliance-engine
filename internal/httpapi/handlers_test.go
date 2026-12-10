package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/FelipeRodrigues05/compliance-engine/internal/compliance"
	"github.com/FelipeRodrigues05/compliance-engine/internal/observability"
	"github.com/FelipeRodrigues05/compliance-engine/internal/postgres"
)

var secret = []byte(strings.Repeat("k", 32))

type fakeService struct {
	submitErr error
	decided   []string
}

func (f *fakeService) SubmitKYC(_ context.Context, userID int64, _ string) (postgres.KYCRecord, error) {
	return postgres.KYCRecord{UserID: userID, Status: "APPROVED", DocumentType: "CPF"}, f.submitErr
}

func (f *fakeService) GetKYC(context.Context, int64) (postgres.KYCRecord, error) {
	return postgres.KYCRecord{}, compliance.ErrNotFound
}

func (f *fakeService) CreditScore(context.Context, int64) (int, error) { return 700, nil }

func (f *fakeService) AMLFlags(context.Context, string, int) ([]postgres.AMLFlag, error) {
	return []postgres.AMLFlag{}, nil
}

func (f *fakeService) ReviewAMLFlag(context.Context, int64, bool, string) (postgres.AMLFlag, error) {
	return postgres.AMLFlag{}, nil
}

func (f *fakeService) PendingReviews(context.Context, int) ([]postgres.Screening, error) {
	return []postgres.Screening{}, nil
}

func (f *fakeService) GetScreening(context.Context, uuid.UUID) (postgres.Screening, error) {
	return postgres.Screening{}, compliance.ErrNotFound
}

func (f *fakeService) DecideReview(_ context.Context, id uuid.UUID, _ bool, reviewer, _ string) (postgres.Screening, error) {
	f.decided = append(f.decided, reviewer)
	return postgres.Screening{ID: id}, nil
}

func token(t *testing.T, claims jwt.MapClaims) string {
	t.Helper()
	if _, ok := claims["exp"]; !ok {
		claims["exp"] = time.Now().Add(time.Hour).Unix()
	}
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(secret)
	if err != nil {
		t.Fatal(err)
	}
	return "Bearer " + signed
}

func newTestHandler(svc Service) http.Handler {
	ready := func(context.Context) error { return nil }
	return NewHandler(svc, ready, observability.NewMetrics(), Options{
		JWTSecret: secret, AnalystClientIDs: []string{"backoffice"},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func do(h http.Handler, method, path, auth, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(context.Background(), method, path, strings.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestAuthentication(t *testing.T) {
	h := newTestHandler(&fakeService{})
	expired := token(t, jwt.MapClaims{"sub": "app", "exp": time.Now().Add(-time.Minute).Unix()})
	noExp, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": "app"}).SignedString(secret)
	otherKey, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "app", "exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString([]byte(strings.Repeat("x", 32)))
	none, _ := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
		"sub": "app", "exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString(jwt.UnsafeAllowNoneSignatureType)

	for name, auth := range map[string]string{
		"missing":        "",
		"expired":        expired,
		"without expiry": "Bearer " + noExp,
		"wrong key":      "Bearer " + otherKey,
		"alg none":       "Bearer " + none,
		"not bearer":     "Basic abc",
	} {
		t.Run(name, func(t *testing.T) {
			if rec := do(h, "GET", "/kyc/credit-score/1", auth, ""); rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", rec.Code)
			}
		})
	}

	if rec := do(h, "GET", "/kyc/credit-score/1", token(t, jwt.MapClaims{"sub": "app"}), ""); rec.Code != http.StatusOK {
		t.Fatalf("valid client token: status = %d, body %s", rec.Code, rec.Body)
	}
	if rec := do(h, "GET", "/health/liveness", "", ""); rec.Code != http.StatusOK {
		t.Fatalf("liveness needs no token, got %d", rec.Code)
	}
}

func TestUserTokenOnlyReachesOwnData(t *testing.T) {
	h := newTestHandler(&fakeService{})
	user7 := token(t, jwt.MapClaims{"sub": "7", "type": "user"})

	if rec := do(h, "GET", "/kyc/credit-score/7", user7, ""); rec.Code != http.StatusOK {
		t.Fatalf("own score: %d", rec.Code)
	}
	if rec := do(h, "GET", "/kyc/credit-score/8", user7, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("other user's score: %d, want 403", rec.Code)
	}
	if rec := do(h, "POST", "/kyc/submit", user7, `{"userId":8,"document":"52998224725"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("KYC for another user: %d, want 403", rec.Code)
	}
}

func TestAnalystEndpoints(t *testing.T) {
	svc := &fakeService{}
	h := newTestHandler(svc)
	id := uuid.NewString()

	cases := map[string]struct {
		auth string
		want int
	}{
		"allow-listed client":               {token(t, jwt.MapClaims{"sub": "backoffice"}), http.StatusOK},
		"other client":                      {token(t, jwt.MapClaims{"sub": "nexwallet-app"}), http.StatusForbidden},
		"user token named like the analyst": {token(t, jwt.MapClaims{"sub": "backoffice", "type": "user"}), http.StatusForbidden},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			rec := do(h, "POST", "/compliance/reviews/"+id+"/approve", c.auth, `{"note":"documents checked"}`)
			if rec.Code != c.want {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, c.want, rec.Body)
			}
		})
	}
	if len(svc.decided) != 1 || svc.decided[0] != "backoffice" {
		t.Fatalf("reviews decided by %v, want only backoffice", svc.decided)
	}
}

func TestErrorMapping(t *testing.T) {
	auth := token(t, jwt.MapClaims{"sub": "app"})
	for _, c := range []struct {
		err  error
		want int
	}{
		{compliance.ErrUserNotFound, http.StatusNotFound},
		{compliance.ErrInvalidDocument, http.StatusBadRequest},
		{compliance.ErrKYCExists, http.StatusConflict},
		{context.DeadlineExceeded, http.StatusInternalServerError},
	} {
		h := newTestHandler(&fakeService{submitErr: c.err})
		rec := do(h, "POST", "/kyc/submit", auth, `{"userId":1,"document":"52998224725"}`)
		if rec.Code != c.want {
			t.Errorf("%v: status = %d, want %d", c.err, rec.Code, c.want)
		}
		var body errorResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Status != c.want || body.Path != "/kyc/submit" {
			t.Errorf("%v: body %s is not an error response", c.err, rec.Body)
		}
	}
}

func TestValidation(t *testing.T) {
	h := newTestHandler(&fakeService{})
	auth := token(t, jwt.MapClaims{"sub": "app"})
	analyst := token(t, jwt.MapClaims{"sub": "backoffice"})

	for _, c := range []struct {
		method, path, auth, body string
		want                     int
	}{
		{"POST", "/kyc/submit", auth, `{"document":"52998224725"}`, http.StatusBadRequest},
		{"POST", "/kyc/submit", auth, `{not json`, http.StatusBadRequest},
		{"GET", "/kyc/abc", auth, "", http.StatusBadRequest},
		{"GET", "/kyc/1", auth, "", http.StatusNotFound},
		{"GET", "/compliance/screenings/not-a-uuid", analyst, "", http.StatusBadRequest},
		{"GET", "/kyc/aml/flags?status=WHATEVER", analyst, "", http.StatusBadRequest},
		{"GET", "/compliance/reviews?limit=0", analyst, "", http.StatusBadRequest},
		{"POST", "/kyc/submit", auth, `{"userId":1,"document":"52998224725"}`, http.StatusCreated},
	} {
		if rec := do(h, c.method, c.path, c.auth, c.body); rec.Code != c.want {
			t.Errorf("%s %s %s: status = %d, want %d", c.method, c.path, c.body, rec.Code, c.want)
		}
	}
}
