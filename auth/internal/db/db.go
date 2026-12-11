// Package db opens the PostgreSQL connection used by Auth.
package db

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

// Open connects to dsn, configures the pool and checks that the Goose
// migrations of Auth are applied. The caller owns the returned pool.
func Open(ctx context.Context, dsn string) (*sql.DB, error) {
	pool, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open PostgreSQL connection: %w", err)
	}
	pool.SetMaxOpenConns(10)
	pool.SetMaxIdleConns(5)
	pool.SetConnMaxLifetime(5 * time.Minute)

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pool.PingContext(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect to PostgreSQL: %w", err)
	}
	rows, err := pool.QueryContext(ctx, "SELECT id, username, password_hash FROM users LIMIT 0")
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("check Auth schema (apply the Goose migrations of auth/migrations before starting): %w", err)
	}
	if err := rows.Close(); err != nil {
		pool.Close()
		return nil, fmt.Errorf("close Auth schema query: %w", err)
	}
	return pool, nil
}
