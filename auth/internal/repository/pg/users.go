// Package pg stores Auth users in PostgreSQL. It implements
// domain.UserRepository and does not validate credentials.
package pg

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/skitchen1992/Ledger/auth/domain"
)

// uniqueViolation is the SQLSTATE of a duplicate key.
const uniqueViolation = "23505"

// Users is the PostgreSQL user repository; the caller owns db.
type Users struct {
	db *sql.DB
}

func NewUsers(db *sql.DB) *Users {
	return &Users{db: db}
}

// Create inserts a user. The UNIQUE constraint on username decides races
// between concurrent registrations of the same name.
func (r *Users) Create(ctx context.Context, username string, passwordHash []byte) (domain.User, error) {
	user := domain.User{Username: username, PasswordHash: passwordHash}
	err := r.db.QueryRowContext(ctx,
		`INSERT INTO users (username, password_hash) VALUES ($1, $2) RETURNING id`,
		username, string(passwordHash)).Scan(&user.ID)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == uniqueViolation {
		return domain.User{}, domain.ErrUserExists
	}
	if err != nil {
		return domain.User{}, fmt.Errorf("insert user: %w", err)
	}
	return user, nil
}

// FindByUsername reads a user by its normalized username.
func (r *Users) FindByUsername(ctx context.Context, username string) (domain.User, bool, error) {
	var user domain.User
	var passwordHash string
	err := r.db.QueryRowContext(ctx,
		`SELECT id, username, password_hash FROM users WHERE username = $1`,
		username).Scan(&user.ID, &user.Username, &passwordHash)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.User{}, false, nil
	}
	if err != nil {
		return domain.User{}, false, fmt.Errorf("select user: %w", err)
	}
	user.PasswordHash = []byte(passwordHash)
	return user, true, nil
}
