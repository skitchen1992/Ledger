package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"math/big"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/skitchen1992/Ledger/ledger/domain"
)

const (
	// reportTTL bounds how long a report can lag behind PostgreSQL when a
	// write could not move the cache generation forward.
	reportTTL    = 30 * time.Second
	cacheTimeout = 500 * time.Millisecond
)

type reporting struct {
	Service
	reports domain.ReportRepository
	cache   domain.ReportCache
}

func NewReporting(base Service, reports domain.ReportRepository, cache domain.ReportCache) ReportingService {
	return &reporting{Service: base, reports: reports, cache: cache}
}

// reportCacheKey is report:summary:<from>:<to>:g<generation>.
func reportCacheKey(from, to string, generation int64) string {
	return "report:summary:" + from + ":" + to + ":g" + strconv.FormatInt(generation, 10)
}

// CreateTransaction invalidates cached reports after a write that may have
// changed the sums, so the next report reads PostgreSQL.
func (s *reporting) CreateTransaction(ctx context.Context, expense Transaction) (Transaction, error) {
	saved, err := s.Service.CreateTransaction(ctx, expense)
	if !rejectedBeforeWrite(err) {
		s.invalidateReports(ctx, "expense")
	}
	return saved, err
}

// ImportTransactions invalidates cached reports once per import, not per element.
func (s *reporting) ImportTransactions(ctx context.Context, transactions []Transaction, workers int) (ImportSummary, error) {
	summary, err := s.Service.ImportTransactions(ctx, transactions, workers)
	if importMayHaveWritten(summary, err) {
		s.invalidateReports(ctx, "bulk import")
	}
	return summary, err
}

// rejectedBeforeWrite reports whether err means nothing was saved: validation
// fails before the unit of work, and an exceeded budget rolls it back. Any
// other error, including cancellation, may follow a committed write.
func rejectedBeforeWrite(err error) bool {
	return errors.Is(err, ErrInvalidInput) || errors.Is(err, ErrBudgetExceeded)
}

func importMayHaveWritten(summary ImportSummary, err error) bool {
	if errors.Is(err, ErrInvalidInput) {
		return false // the request was rejected before any element
	}
	if err != nil || summary.Accepted > 0 {
		return true
	}
	for _, rejected := range summary.Errors {
		if !rejectedBeforeWrite(rejected.Err) {
			return true
		}
	}
	return false
}

// invalidateReports moves the cache generation forward. The write is already
// committed, so a canceled request must not skip it; if Redis fails, the write
// still succeeds and cached reports lag behind for at most reportTTL.
func (s *reporting) invalidateReports(ctx context.Context, write string) {
	if s.cache == nil {
		return
	}
	cacheCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cacheTimeout)
	defer cancel()
	generation, err := s.cache.NextGeneration(cacheCtx)
	if err != nil {
		log.Printf("report cache invalidation after %s failed: %v; reports may lag for up to %s", write, err, reportTTL)
		return
	}
	log.Printf("report cache invalidated after %s: generation=%d", write, generation)
}

// GetReportSummary includes both dates and tolerates cache failures.
func (s *reporting) GetReportSummary(ctx context.Context, from, to string) (ReportSummary, error) {
	start, err := parseDate(from)
	if err != nil {
		return ReportSummary{}, err
	}
	end, err := parseDate(to)
	if err != nil {
		return ReportSummary{}, err
	}
	if start.After(end) {
		return ReportSummary{}, fmt.Errorf("%w: from must not be after to", ErrInvalidInput)
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return ReportSummary{}, err
	}
	// key stays empty when the cache is off or its generation is unknown:
	// then the report is neither read from nor written to the cache.
	key := ""
	if s.cache != nil {
		cacheCtx, cacheCancel := context.WithTimeout(ctx, cacheTimeout)
		// The generation is read before PostgreSQL. A write committed after
		// this point moves it forward, so sums read before that write are
		// saved under a generation that is no longer read.
		generation, generationErr := s.cache.Generation(cacheCtx)
		var data []byte
		var cacheErr error
		if generationErr == nil {
			key = reportCacheKey(from, to, generation)
			data, cacheErr = s.cache.Get(cacheCtx, key)
		}
		cacheCancel()
		if err := ctx.Err(); err != nil {
			return ReportSummary{}, err
		}
		switch {
		case generationErr != nil:
			log.Printf("report cache generation read failed: %v; reading PostgreSQL without cache", generationErr)
		case cacheErr == nil:
			var cached ReportSummary
			if json.Unmarshal(data, &cached) == nil && cached.From == from && cached.To == to && cached.Categories != nil {
				log.Printf("report cache hit key=%s", key)
				return s.withBudgets(ctx, cached)
			}
			log.Printf("report cache invalid JSON/value key=%s; reading PostgreSQL", key)
		case !errors.Is(cacheErr, domain.ErrCacheMiss):
			log.Printf("report cache read failed key=%s: %v", key, cacheErr)
		}
	}
	if key != "" {
		log.Printf("report cache miss key=%s", key)
	}
	report, err := s.calculateReport(ctx, from, to)
	if err != nil {
		return ReportSummary{}, err
	}
	if key != "" {
		data, err := json.Marshal(report)
		if err != nil {
			return ReportSummary{}, fmt.Errorf("encode report summary: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return ReportSummary{}, err
		}
		cacheCtx, cacheCancel := context.WithTimeout(ctx, cacheTimeout)
		if err := s.cache.Set(cacheCtx, key, data, reportTTL); err != nil {
			log.Printf("report cache write failed key=%s: %v", key, err)
		}
		cacheCancel()
	}
	if err := ctx.Err(); err != nil {
		return ReportSummary{}, err
	}
	return s.withBudgets(ctx, report)
}

// withBudgets adds the limit and the share of it spent in the period to every
// category with a budget; a budgeted category without expenses in the period
// gets amount 0. Only the sums are cached: budgets are read on every call, so
// a cached report shows current limits. The total is not changed.
func (s *reporting) withBudgets(ctx context.Context, report ReportSummary) (ReportSummary, error) {
	budgets, err := s.reports.ListBudgets(ctx)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ReportSummary{}, ctxErr
	}
	if err != nil {
		return ReportSummary{}, fmt.Errorf("list report budgets: %w", err)
	}
	limits := make(map[string]float64, len(budgets))
	for _, budget := range budgets {
		limits[budget.Category] = budget.Limit
	}
	categories := make([]domain.CategoryTotal, 0, len(report.Categories)+len(budgets))
	present := make(map[string]bool, len(report.Categories))
	for _, category := range report.Categories {
		present[category.Category] = true
		categories = append(categories, domain.CategoryTotal{Category: category.Category, Amount: category.Amount})
	}
	for _, budget := range budgets {
		if !present[budget.Category] {
			categories = append(categories, domain.CategoryTotal{Category: budget.Category})
		}
	}
	sort.Slice(categories, func(i, j int) bool { return categories[i].Category < categories[j].Category })
	for index := range categories {
		limit, found := limits[categories[index].Category]
		if !found {
			continue
		}
		percent, err := budgetPercent(categories[index].Amount, limit)
		if err != nil {
			return ReportSummary{}, fmt.Errorf("budget usage of %q: %w", categories[index].Category, err)
		}
		categories[index].Limit = &limit
		categories[index].BudgetPercent = &percent
	}
	report.Categories = categories
	return report, nil
}

// budgetPercent returns amount / limit * 100 rounded half away from zero to
// hundredths, computed on exact decimals of both values.
func budgetPercent(amount, limit float64) (float64, error) {
	if limit <= 0 || math.IsNaN(limit) || math.IsInf(limit, 0) {
		return 0, fmt.Errorf("invalid budget limit %v", limit)
	}
	ratio := new(big.Rat).Quo(new(big.Rat).Mul(decimalAmount(amount), big.NewRat(100, 1)), decimalAmount(limit))
	return strconv.ParseFloat(ratio.FloatString(2), 64)
}

func (s *reporting) calculateReport(ctx context.Context, from, to string) (ReportSummary, error) {
	workersCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	done := make(chan struct{})
	heartbeatDone := make(chan struct{})
	go reportHeartbeat(workersCtx, done, heartbeatDone)
	defer func() {
		close(done)
		<-heartbeatDone
	}()

	if err := ctx.Err(); err != nil {
		return ReportSummary{}, err
	}
	categories, err := s.reports.ListReportCategories(workersCtx, from, to)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ReportSummary{}, ctxErr
	}
	if err != nil {
		cancel(err)
		return ReportSummary{}, fmt.Errorf("list report categories: %w", err)
	}
	sort.Strings(categories)
	amounts := make([]*big.Rat, len(categories))
	var workers sync.WaitGroup
	for index, category := range categories {
		workers.Add(1)
		go func(index int, category string) {
			defer workers.Done()
			if workersCtx.Err() != nil {
				return
			}
			amount, err := s.reports.SumReportCategory(workersCtx, category, from, to)
			if err != nil {
				cancel(fmt.Errorf("sum report category %q: %w", category, err))
				return
			}
			// Each worker owns its slot; only the caller merges after Wait.
			amounts[index] = amount
		}(index, category)
	}
	workers.Wait()
	if err := ctx.Err(); err != nil {
		return ReportSummary{}, err
	}
	if err := context.Cause(workersCtx); err != nil {
		return ReportSummary{}, err
	}
	report := ReportSummary{From: from, To: to, Categories: make([]domain.CategoryTotal, 0, len(categories))}
	total := new(big.Rat)
	for index, category := range categories {
		if err := ctx.Err(); err != nil {
			return ReportSummary{}, err
		}
		total.Add(total, amounts[index])
		amount, _ := amounts[index].Float64()
		if math.IsInf(amount, 0) {
			return ReportSummary{}, fmt.Errorf("report category %q total exceeds float64 range", category)
		}
		report.Categories = append(report.Categories, domain.CategoryTotal{Category: category, Amount: amount})
	}
	report.Total, _ = total.Float64()
	if math.IsInf(report.Total, 0) {
		return ReportSummary{}, errors.New("report total exceeds float64 range")
	}
	return report, nil
}

func reportHeartbeat(ctx context.Context, done <-chan struct{}, stopped chan<- struct{}) {
	ticker := time.NewTicker(400 * time.Millisecond)
	defer func() {
		ticker.Stop()
		if ctx.Err() != nil {
			log.Printf("report heartbeat stopped; calculation interrupted by ctx.Done(): %v", context.Cause(ctx))
		} else {
			log.Printf("report heartbeat stopped; calculation completed")
		}
		close(stopped)
	}()
	for {
		select {
		case <-ticker.C:
			log.Printf("report calculation running")
		case <-ctx.Done():
			return
		case <-done:
			return
		}
	}
}
