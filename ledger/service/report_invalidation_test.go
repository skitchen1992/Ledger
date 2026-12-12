package service_test

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/big"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skitchen1992/Ledger/ledger/domain"
	"github.com/skitchen1992/Ledger/ledger/service"
)

// memoryReportCache is a ReportCache with a generation counter, like Redis.
type memoryReportCache struct {
	mu            sync.Mutex
	entries       map[string][]byte
	generation    int64
	generationErr error // Generation fails with it when set
	nextErr       error // NextGeneration fails with it when set
	reads, writes int
}

func newMemoryReportCache() *memoryReportCache {
	return &memoryReportCache{entries: map[string][]byte{}}
}

func (c *memoryReportCache) Generation(context.Context) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.generationErr != nil {
		return 0, c.generationErr
	}
	return c.generation, nil
}

func (c *memoryReportCache) NextGeneration(ctx context.Context) (int64, error) {
	// Redis would refuse a canceled context, losing the invalidation.
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.nextErr != nil {
		return 0, c.nextErr
	}
	c.generation++
	return c.generation, nil
}

func (c *memoryReportCache) Get(_ context.Context, key string) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads++
	data, found := c.entries[key]
	if !found {
		return nil, domain.ErrCacheMiss
	}
	return data, nil
}

func (c *memoryReportCache) Set(_ context.Context, key string, data []byte, _ time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writes++
	c.entries[key] = append([]byte(nil), data...)
	return nil
}

func (c *memoryReportCache) state() (generation int64, entries map[string]string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entries = make(map[string]string, len(c.entries))
	for key, data := range c.entries {
		entries[key] = string(data)
	}
	return c.generation, entries
}

// writeServiceStub stands in for the base service and reports a chosen write
// outcome; the other Service methods are not called.
type writeServiceStub struct {
	service.Service
	create func(context.Context, service.Transaction) (service.Transaction, error)
	bulk   func(context.Context, []service.Transaction, int) (service.ImportSummary, error)
}

func (s writeServiceStub) CreateTransaction(ctx context.Context, tx service.Transaction) (service.Transaction, error) {
	return s.create(ctx, tx)
}

func (s writeServiceStub) ImportTransactions(ctx context.Context, transactions []service.Transaction, workers int) (service.ImportSummary, error) {
	return s.bulk(ctx, transactions, workers)
}

// foodRepository reports one category whose PostgreSQL total is food.
func foodRepository(food *atomic.Int64) reportRepositoryStub {
	return reportRepositoryStub{
		list: func(context.Context, string, string) ([]string, error) { return []string{"food"}, nil },
		sum: func(context.Context, string, string, string) (*big.Rat, error) {
			return big.NewRat(food.Load(), 1), nil
		},
	}
}

func reportTotal(t *testing.T, s service.ReportingService) float64 {
	t.Helper()
	report, err := s.GetReportSummary(context.Background(), "2026-11-01", "2026-11-30")
	if err != nil {
		t.Fatal(err)
	}
	return report.Total
}

func captureLog(t *testing.T) *reportLog {
	t.Helper()
	output := &reportLog{running: make(chan struct{}, 1)}
	previous := log.Writer()
	log.SetOutput(output)
	t.Cleanup(func() { log.SetOutput(previous) })
	return output
}

var importBatch = []service.Transaction{
	{Category: "food", Amount: 10, Date: "2026-11-02"},
	{Category: "food", Amount: 10, Date: "2026-11-03"},
	{Category: "food", Amount: 10, Date: "2026-11-04"},
}

// A write that may have changed PostgreSQL moves the cache generation forward
// once, so the very next report is recalculated. A write that certainly saved
// nothing keeps the cached report. The proof is observable: PostgreSQL is
// changed directly before the write, and only a recalculation can see it.
func TestReportCacheIsInvalidatedByWritesThatMayHaveSavedExpenses(t *testing.T) {
	storageFailure := errors.New("connection reset during commit")
	for _, c := range []struct {
		name        string
		bulk        bool
		commit      bool // the base write changes PostgreSQL
		cancel      bool // the request is canceled during the write
		summary     service.ImportSummary
		err         error // returned by the base write
		invalidates bool
	}{
		{name: "saved expense", commit: true, invalidates: true},
		{name: "invalid expense", err: domain.ValidationError{Cause: errors.New("category must not be empty")}},
		{name: "invalid date", err: fmt.Errorf("%w: date must be a valid YYYY-MM-DD", service.ErrInvalidInput)},
		{name: "budget exceeded", err: fmt.Errorf("category %q: %w", "food", service.ErrBudgetExceeded)},
		{name: "storage error after commit", commit: true, err: storageFailure, invalidates: true},
		{name: "request canceled after commit", commit: true, cancel: true, err: context.Canceled, invalidates: true},
		{name: "bulk import saved elements", bulk: true, commit: true,
			summary: service.ImportSummary{Accepted: 3}, invalidates: true},
		{name: "bulk import with invalid workers", bulk: true,
			err: fmt.Errorf("%w: workers must be between 1 and 32", service.ErrInvalidInput)},
		{name: "bulk import rejected every element", bulk: true, summary: service.ImportSummary{Rejected: 3, Errors: []service.ImportError{
			{Index: 0, Err: domain.ValidationError{Cause: errors.New("amount must be positive")}},
			{Index: 1, Err: fmt.Errorf("%w: date must be a valid YYYY-MM-DD", service.ErrInvalidInput)},
			{Index: 2, Err: fmt.Errorf("category %q: %w", "food", service.ErrBudgetExceeded)},
		}}},
		{name: "bulk import element failed in storage", bulk: true, commit: true, summary: service.ImportSummary{
			Rejected: 1, Errors: []service.ImportError{{Index: 0, Err: storageFailure}}}, invalidates: true},
		{name: "bulk import interrupted", bulk: true, commit: true, cancel: true, summary: service.ImportSummary{Accepted: 1},
			err: fmt.Errorf("bulk import interrupted after 1 of 3 transactions: %w", context.Canceled), invalidates: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			output := captureLog(t)
			var food atomic.Int64
			food.Store(450)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			finishWrite := func() {
				if c.commit {
					food.Add(30)
				}
				if c.cancel {
					cancel()
				}
			}
			base := writeServiceStub{
				create: func(_ context.Context, tx service.Transaction) (service.Transaction, error) {
					finishWrite()
					if c.err != nil {
						return service.Transaction{}, c.err
					}
					tx.ID = 7
					return tx, nil
				},
				bulk: func(context.Context, []service.Transaction, int) (service.ImportSummary, error) {
					finishWrite()
					return c.summary, c.err
				},
			}
			cache := newMemoryReportCache()
			s := service.NewReporting(base, foodRepository(&food), cache)
			if got := reportTotal(t, s); got != 450 {
				t.Fatalf("first report = %v, want 450", got)
			}
			food.Store(470)

			write := "expense"
			if c.bulk {
				write = "bulk import"
				summary, err := s.ImportTransactions(ctx, importBatch, 2)
				if !reflect.DeepEqual(summary, c.summary) || err != c.err {
					t.Fatalf("import returned %+v, %v; want the base result %+v, %v", summary, err, c.summary, c.err)
				}
			} else {
				expense := service.Transaction{Category: "food", Amount: 30, Date: "2026-11-02"}
				saved, err := s.CreateTransaction(ctx, expense)
				want := service.Transaction{}
				if c.err == nil {
					want = expense
					want.ID = 7
				}
				if saved != want || err != c.err {
					t.Fatalf("create returned %+v, %v; want the base result %+v, %v", saved, err, want, c.err)
				}
			}

			want, wantGeneration := 450.0, int64(0)
			if c.invalidates {
				want, wantGeneration = float64(food.Load()), 1
			}
			if got := reportTotal(t, s); got != want {
				t.Errorf("report after the write = %v, want %v", got, want)
			}
			if generation, _ := cache.state(); generation != wantGeneration {
				t.Errorf("cache generation = %d, want %d: one move per write call", generation, wantGeneration)
			}
			logged := strings.Contains(output.String(), "report cache invalidated after "+write+": generation=1")
			if logged != c.invalidates {
				t.Errorf("invalidation logged = %v, want %v; log:\n%s", logged, c.invalidates, output)
			}
		})
	}
}

// Redis failing after a committed write must not turn the write into an
// error: the expense is saved and cached reports lag for at most the TTL.
func TestReportCacheInvalidationFailureKeepsTheWriteResult(t *testing.T) {
	output := captureLog(t)
	var food atomic.Int64
	food.Store(450)
	base := writeServiceStub{
		create: func(_ context.Context, tx service.Transaction) (service.Transaction, error) {
			food.Add(30)
			tx.ID = 7
			return tx, nil
		},
		bulk: func(context.Context, []service.Transaction, int) (service.ImportSummary, error) {
			food.Add(30)
			return service.ImportSummary{Accepted: 3}, nil
		},
	}
	cache := newMemoryReportCache()
	cache.nextErr = errors.New("redis: connection refused")
	s := service.NewReporting(base, foodRepository(&food), cache)
	if got := reportTotal(t, s); got != 450 {
		t.Fatalf("first report = %v, want 450", got)
	}
	saved, err := s.CreateTransaction(context.Background(), service.Transaction{Category: "food", Amount: 30, Date: "2026-11-02"})
	if err != nil || saved.ID != 7 {
		t.Fatalf("committed expense returned %+v, %v; want it saved without error", saved, err)
	}
	summary, err := s.ImportTransactions(context.Background(), importBatch, 2)
	if err != nil || summary.Accepted != 3 {
		t.Fatalf("committed import returned %+v, %v; want 3 accepted without error", summary, err)
	}
	for _, write := range []string{"expense", "bulk import"} {
		if want := "report cache invalidation after " + write + " failed: redis: connection refused; reports may lag for up to 30s"; !strings.Contains(output.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, output)
		}
	}
	if got := reportTotal(t, s); got != 450 {
		t.Errorf("report = %v, want the cached 450 until the TTL expires", got)
	}
}

// The generation is read before PostgreSQL. Sums read just before a
// concurrent write commits are saved under the old generation, and the next
// report, which reads the new generation, recalculates.
func TestReportSumsReadBeforeAConcurrentWriteAreNotServedAfterIt(t *testing.T) {
	captureLog(t)
	var food atomic.Int64
	food.Store(450)
	var s service.ReportingService
	var once sync.Once
	repo := foodRepository(&food)
	repo.sum = func(context.Context, string, string, string) (*big.Rat, error) {
		amount := food.Load()
		once.Do(func() {
			// The write commits and invalidates while this report still holds the old sum.
			if _, err := s.CreateTransaction(context.Background(), service.Transaction{Category: "food", Amount: 30, Date: "2026-11-02"}); err != nil {
				t.Error(err)
			}
		})
		return big.NewRat(amount, 1), nil
	}
	base := writeServiceStub{create: func(_ context.Context, tx service.Transaction) (service.Transaction, error) {
		food.Add(30)
		return tx, nil
	}}
	cache := newMemoryReportCache()
	s = service.NewReporting(base, repo, cache)
	if got := reportTotal(t, s); got != 450 {
		t.Fatalf("report racing the write = %v, want the sum it read, 450", got)
	}
	if got := reportTotal(t, s); got != 480 {
		t.Fatalf("report after the write = %v, want 480", got)
	}
	generation, entries := cache.state()
	stale, fresh := entries["report:summary:2026-11-01:2026-11-30:g0"], entries["report:summary:2026-11-01:2026-11-30:g1"]
	if generation != 1 || !strings.Contains(stale, `"total":450`) || !strings.Contains(fresh, `"total":480`) {
		keys := make([]string, 0, len(entries))
		for key := range entries {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		t.Errorf("generation = %d, keys %v; want the old sum under g0 and the new one under g1: g0=%s g1=%s", generation, keys, stale, fresh)
	}
}

// Without a known generation the service cannot tell a current entry from a
// stale one, so it neither reads nor writes the cache.
func TestReportCacheGenerationFailureBypassesTheCache(t *testing.T) {
	output := captureLog(t)
	var food atomic.Int64
	food.Store(450)
	cache := newMemoryReportCache()
	cache.generationErr = errors.New("redis: i/o timeout")
	s := service.NewReporting(service.New(nil, nil, nil), foodRepository(&food), cache)
	if got := reportTotal(t, s); got != 450 {
		t.Fatalf("first report = %v, want 450", got)
	}
	food.Store(470)
	if got := reportTotal(t, s); got != 470 {
		t.Fatalf("second report = %v, want 470 recalculated from PostgreSQL", got)
	}
	if cache.reads != 0 || cache.writes != 0 {
		t.Errorf("cache was used without a generation: %d reads, %d writes", cache.reads, cache.writes)
	}
	if want := "report cache generation read failed: redis: i/o timeout; reading PostgreSQL without cache"; !strings.Contains(output.String(), want) {
		t.Errorf("log lacks %q:\n%s", want, output)
	}
}
