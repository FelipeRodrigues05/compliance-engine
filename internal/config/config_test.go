package config

import (
	"log/slog"
	"strings"
	"testing"
	"time"
)

func getenv(vars map[string]string) func(string) string {
	return func(k string) string { return vars[k] }
}

func TestLoadDefaults(t *testing.T) {
	c, err := Load(getenv(map[string]string{
		"DATABASE_URL":       "postgres://x",
		"AMQP_URL":           "amqp://x",
		"JWT_SECRET":         strings.Repeat("s", 32),
		"ANALYST_CLIENT_IDS": " backoffice , ,auditor",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.HTTPAddr != ":8090" || c.RiskRejectMax != 50 || c.RiskReviewMax != 80 ||
		c.PreApprovalTTL != 24*time.Hour || c.LogLevel != slog.LevelInfo || !c.MigrateOnStart {
		t.Fatalf("unexpected defaults: %+v", c)
	}
	if len(c.AnalystClientIDs) != 2 || c.AnalystClientIDs[0] != "backoffice" || c.AnalystClientIDs[1] != "auditor" {
		t.Fatalf("AnalystClientIDs = %q", c.AnalystClientIDs)
	}
}

func TestLoadReportsEveryProblem(t *testing.T) {
	_, err := Load(getenv(map[string]string{
		"JWT_SECRET":        "short",
		"SCREENING_MAX_AGE": "ten seconds",
	}))
	if err == nil {
		t.Fatal("Load accepted an invalid configuration")
	}
	for _, want := range []string{"DATABASE_URL is required", "AMQP_URL is required", "JWT_SECRET must be", "SCREENING_MAX_AGE"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}
