package domain

import (
	"context"
	"errors"
	"math/big"
	"time"
)

type BudgetRepository interface {
	SetBudget(context.Context, Budget) error
	GetBudget(context.Context, string) (Budget, bool, error)
	ListBudgets(context.Context) ([]Budget, error)
}

type ExpenseRepository interface {
	InsertTransaction(context.Context, Transaction) (Transaction, error)
	ListTransactions(context.Context) ([]Transaction, error)
	// SumByCategory returns an exact decimal total, including zero for no expenses.
	SumByCategory(context.Context, string) (*big.Rat, error)
}

// UnitOfWork serializes changes to a category and commits the callback atomically.
// Callback repositories share the same unit; an error rolls back all its writes.
type UnitOfWork interface {
	WithinCategory(context.Context, string, func(BudgetRepository, ExpenseRepository) error) error
}

// CategoryTotal is one report row. Limit and BudgetPercent are set only for a
// category with a budget: BudgetPercent is Amount / Limit * 100 for the period,
// rounded to hundredths.
type CategoryTotal struct {
	Category      string   `json:"category"`
	Amount        float64  `json:"amount"`
	Limit         *float64 `json:"limit,omitempty"`
	BudgetPercent *float64 `json:"budget_percent,omitempty"`
}

type ReportSummary struct {
	From       string          `json:"from"`
	To         string          `json:"to"`
	Total      float64         `json:"total"`
	Categories []CategoryTotal `json:"categories"`
}

type ReportRepository interface {
	ListReportCategories(context.Context, string, string) ([]string, error)
	// SumReportCategory returns an exact total for one category, including zero.
	SumReportCategory(context.Context, string, string, string) (*big.Rat, error)
	// ListBudgets returns every category budget; the report adds their usage.
	ListBudgets(context.Context) ([]Budget, error)
}

var ErrCacheMiss = errors.New("report cache miss")

// ReportCache keeps report sums for a short TTL. Keys include the cache
// generation: after a write of expenses the service moves it forward, so sums
// saved under an older generation are no longer read and expire by their TTL.
type ReportCache interface {
	// Generation returns the current generation, 0 before the first write.
	Generation(context.Context) (int64, error)
	// NextGeneration moves the generation forward and returns the new one.
	NextGeneration(context.Context) (int64, error)
	Get(context.Context, string) ([]byte, error)
	Set(context.Context, string, []byte, time.Duration) error
}

var ErrInvalidInput = errors.New("invalid input")

// ValidationError preserves the original public validation message and its cause.
type ValidationError struct{ Cause error }

func (e ValidationError) Error() string        { return e.Cause.Error() }
func (e ValidationError) Unwrap() error        { return e.Cause }
func (e ValidationError) Is(target error) bool { return target == ErrInvalidInput }
