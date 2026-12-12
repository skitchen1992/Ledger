package api

import ledgerv1 "github.com/skitchen1992/Ledger/gateway/ledger/v1"

// CreateTransactionRequest содержит клиентские поля расхода; ID назначает Ledger.
type CreateTransactionRequest struct {
	Amount      float64 `json:"amount"`
	Category    string  `json:"category"`
	Description string  `json:"description"`
	Date        string  `json:"date"`
}

// TransactionResponse описывает публичное представление сохранённого расхода.
type TransactionResponse struct {
	ID          int     `json:"id"`
	Amount      float64 `json:"amount"`
	Category    string  `json:"category"`
	Description string  `json:"description"`
	Date        string  `json:"date"`
}

// BulkImportResponse — сводка POST /api/transactions/bulk; errors упорядочены по index.
type BulkImportResponse struct {
	Accepted int64             `json:"accepted"`
	Rejected int64             `json:"rejected"`
	Errors   []BulkImportError `json:"errors"`
}

// BulkImportError связывает отклонённый элемент входного массива с причиной.
type BulkImportError struct {
	Index int    `json:"index"`
	Error string `json:"error"`
}

// CreateBudgetRequest используется для создания и обновления лимита категории.
type CreateBudgetRequest struct {
	Category string  `json:"category"`
	Limit    float64 `json:"limit"`
}

// BudgetResponse описывает публичное представление бюджета категории.
type BudgetResponse struct {
	Category string  `json:"category"`
	Limit    float64 `json:"limit"`
}

// ReportResponse — отчёт GET /api/reports/summary: итог за интервал и категории
// по алфавиту (с расходами за интервал и все категории с бюджетом).
type ReportResponse struct {
	From       string                   `json:"from"`
	To         string                   `json:"to"`
	Total      float64                  `json:"total"`
	Categories []CategoryReportResponse `json:"categories"`
}

// CategoryReportResponse — строка отчёта. limit и budget_percent (доля лимита,
// потраченная за интервал, в процентах) есть только у категорий с бюджетом.
type CategoryReportResponse struct {
	Category      string   `json:"category"`
	Amount        float64  `json:"amount"`
	Limit         *float64 `json:"limit,omitempty"`
	BudgetPercent *float64 `json:"budget_percent,omitempty"`
}

// readyResponse — тело успешного GET /ready.
type readyResponse struct {
	Status string `json:"status"`
}

func (r CreateTransactionRequest) toProto() *ledgerv1.CreateTransactionRequest {
	return &ledgerv1.CreateTransactionRequest{
		Amount: r.Amount, Category: r.Category, Description: r.Description, Date: r.Date,
	}
}

func transactionResponse(tx *ledgerv1.Transaction) TransactionResponse {
	return TransactionResponse{
		ID: int(tx.GetId()), Amount: tx.GetAmount(), Category: tx.GetCategory(),
		Description: tx.GetDescription(), Date: tx.GetDate(),
	}
}

func reportResponse(summary *ledgerv1.ReportSummaryResponse) ReportResponse {
	response := ReportResponse{
		From: summary.GetFrom(), To: summary.GetTo(), Total: summary.GetTotal(),
		Categories: make([]CategoryReportResponse, 0, len(summary.GetCategories())),
	}
	for _, category := range summary.GetCategories() {
		// Limit and BudgetPercent are nil for a category without a budget.
		response.Categories = append(response.Categories, CategoryReportResponse{
			Category: category.GetCategory(), Amount: category.GetAmount(),
			Limit: category.Limit, BudgetPercent: category.BudgetPercent,
		})
	}
	return response
}

func (r CreateBudgetRequest) toProto() *ledgerv1.CreateBudgetRequest {
	return &ledgerv1.CreateBudgetRequest{Category: r.Category, Limit: r.Limit}
}

func budgetResponse(b *ledgerv1.Budget) BudgetResponse {
	return BudgetResponse{Category: b.GetCategory(), Limit: b.GetLimit()}
}

// CredentialsRequest — тело POST /api/auth/register и POST /api/auth/login.
type CredentialsRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// UserResponse описывает зарегистрированного пользователя.
type UserResponse struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
}

// TokenResponse — access-токен для заголовка `Authorization: Bearer <access_token>`.
type TokenResponse struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	ExpiresIn   int64  `json:"expires_in"`
}
