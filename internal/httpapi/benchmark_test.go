package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/FelipeRodrigues05/compliance-engine/internal/creditscore"
	"github.com/golang-jwt/jwt/v5"
	"github.com/shopspring/decimal"
)

const (
	benchmarkWarmup      = 3 * time.Second
	benchmarkMeasurement = 4 * time.Second
	benchmarkTrials      = 3
)

type scoreFixture struct {
	fakeService
	accounts []creditscore.Account
	now      time.Time
}

func (s *scoreFixture) CreditScore(context.Context, int64) (int, error) {
	return creditscore.Calculate(true, s.accounts, s.now), nil
}

type benchmarkScenario struct {
	path          string
	authorization string
}

type benchmarkRun struct {
	Path         string          `json:"path"`
	Concurrency  int             `json:"concurrency"`
	Trial        int             `json:"trial"`
	Seconds      float64         `json:"seconds"`
	StatusCounts map[int]int64   `json:"statusCounts"`
	LatencyUS    map[int64]int64 `json:"latencyUs"`
}

func TestHTTPBenchmark(t *testing.T) {
	output := os.Getenv("NEXWALLET_BENCHMARK_OUTPUT")
	if output == "" {
		t.Skip("set NEXWALLET_BENCHMARK_OUTPUT to run the benchmark")
	}

	now := time.Date(2026, time.December, 10, 0, 0, 0, 0, time.UTC)
	h := newTestHandler(&scoreFixture{now: now, accounts: []creditscore.Account{
		{Balance: decimal.NewFromInt(2700), OpenedAt: now.AddDate(-1, 0, 0)},
		{Balance: decimal.NewFromInt(400), OpenedAt: now.AddDate(0, -2, 0)},
	}})
	scenarios := []benchmarkScenario{
		{path: "/health/liveness"},
		{path: "/kyc/credit-score/7", authorization: token(t, jwt.MapClaims{"sub": "7", "type": "user"})},
	}
	for i, want := range []string{"{\"status\":\"UP\"}\n", "{\"score\":900}\n"} {
		scenario := scenarios[i]
		rec := do(h, http.MethodGet, scenario.path, scenario.authorization, "")
		if rec.Code != http.StatusOK || rec.Body.String() != want {
			t.Fatalf("preflight %s: got %d %q, want 200 %q", scenario.path, rec.Code, rec.Body.String(), want)
		}
	}

	var runs []benchmarkRun
	for _, scenario := range scenarios {
		for _, concurrency := range []int{1, 8, 32} {
			checkBenchmarkStatuses(t, measureHandler(h, scenario, concurrency, 0, benchmarkWarmup))
			for trial := 1; trial <= benchmarkTrials; trial++ {
				runs = append(runs, measureHandler(h, scenario, concurrency, trial, benchmarkMeasurement))
			}
		}
	}

	data, err := json.MarshalIndent(map[string]any{
		"service": "compliance-engine", "mode": "handler-fixture", "runtime": runtime.Version(),
		"gomaxprocs": runtime.GOMAXPROCS(0), "warmup_seconds": benchmarkWarmup.Seconds(),
		"measurement_seconds": benchmarkMeasurement.Seconds(), "runs": runs,
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(output, append(data, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, run := range runs {
		checkBenchmarkStatuses(t, run)
	}
}

func checkBenchmarkStatuses(t *testing.T, run benchmarkRun) {
	t.Helper()
	if len(run.StatusCounts) != 1 || run.StatusCounts[http.StatusOK] == 0 {
		t.Errorf("%s at concurrency %d trial %d: statuses %v", run.Path, run.Concurrency, run.Trial, run.StatusCounts)
	}
}

func measureHandler(h http.Handler, scenario benchmarkScenario, concurrency, trial int, duration time.Duration) benchmarkRun {
	type workerResult struct {
		statuses map[int]int64
		hist     map[int64]int64
		finished time.Time
	}
	results := make(chan workerResult, concurrency)
	start := make(chan struct{})
	var ready sync.WaitGroup
	ready.Add(concurrency)
	var deadline time.Time

	for range concurrency {
		go func() {
			statuses := make(map[int]int64)
			hist := make(map[int64]int64)
			ready.Done()
			<-start
			for began := time.Now(); began.Before(deadline); began = time.Now() {
				rec := do(h, http.MethodGet, scenario.path, scenario.authorization, "")
				micros := time.Since(began).Microseconds()
				statuses[rec.Code]++
				if rec.Code == http.StatusOK && trial != 0 {
					hist[micros]++
				}
			}
			results <- workerResult{statuses, hist, time.Now()}
		}()
	}
	ready.Wait()
	began := time.Now()
	deadline = began.Add(duration)
	close(start)

	run := benchmarkRun{
		Path: scenario.path, Concurrency: concurrency, Trial: trial,
		StatusCounts: make(map[int]int64), LatencyUS: make(map[int64]int64),
	}
	finished := began
	for range concurrency {
		result := <-results
		for status, count := range result.statuses {
			run.StatusCounts[status] += count
		}
		for latency, count := range result.hist {
			run.LatencyUS[latency] += count
		}
		if result.finished.After(finished) {
			finished = result.finished
		}
	}
	run.Seconds = finished.Sub(began).Seconds()
	return run
}
