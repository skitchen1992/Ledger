package pg_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/skitchen1992/Ledger/auth/domain"
	"github.com/skitchen1992/Ledger/auth/internal/db"
	"github.com/skitchen1992/Ledger/auth/internal/repository/pg"
)

// newSchemaDSN creates a random schema for one test and returns a DSN whose
// search_path points to it. Only that schema is dropped afterwards.
func newSchemaDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("AUTH_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set AUTH_TEST_DATABASE_URL to run PostgreSQL integration tests")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	var random [12]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	// The identifier contains only this fixed prefix and generated hexadecimal.
	schema := "auth_test_" + hex.EncodeToString(random[:])
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := admin.ExecContext(ctx, `CREATE SCHEMA "`+schema+`"`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, `DROP SCHEMA "`+schema+`" CASCADE`); err != nil {
			t.Errorf("clean up test schema: %v", err)
		}
	})
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	// pgx sends unknown DSN parameters as run-time parameters.
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

// applyMigrations runs the Up sections of the real Goose migrations.
func applyMigrations(t *testing.T, pool *sql.DB) {
	t.Helper()
	paths, err := filepath.Glob("../../../migrations/*.sql")
	if err != nil || len(paths) == 0 {
		t.Fatalf("find Auth migrations: paths=%v, err=%v", paths, err)
	}
	for _, path := range paths {
		migration, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		up, _, ok := strings.Cut(string(migration), "-- +goose Down")
		if !ok || !strings.Contains(up, "-- +goose Up") {
			t.Fatalf("migration %s needs Goose Up and Down sections", path)
		}
		if _, err := pool.Exec(up); err != nil {
			t.Fatalf("apply %s: %v", path, err)
		}
	}
}

func openMigrated(t *testing.T) *sql.DB {
	t.Helper()
	dsn := newSchemaDSN(t)
	raw, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	applyMigrations(t, raw)
	raw.Close()
	pool, err := db.Open(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	return pool
}

func TestOpenRequiresMigratedSchema(t *testing.T) {
	_, err := db.Open(context.Background(), newSchemaDSN(t))
	if err == nil || !strings.Contains(err.Error(), "apply the Goose migrations") {
		t.Errorf("Open on an empty schema: %v, want a migration hint", err)
	}
}

func TestUsersCreateAndFind(t *testing.T) {
	users := pg.NewUsers(openMigrated(t))
	ctx := context.Background()
	created, err := users.Create(ctx, "alice", []byte("$2a$04$hash"))
	if err != nil {
		t.Fatal(err)
	}
	if created.ID <= 0 || created.Username != "alice" {
		t.Errorf("created = %+v, want an assigned ID", created)
	}
	found, ok, err := users.FindByUsername(ctx, "alice")
	if err != nil || !ok {
		t.Fatalf("FindByUsername = %v, %v", ok, err)
	}
	if found.ID != created.ID || found.Username != "alice" || string(found.PasswordHash) != "$2a$04$hash" {
		t.Errorf("found = %+v, want the stored user", found)
	}
	if _, ok, err := users.FindByUsername(ctx, "bob"); ok || err != nil {
		t.Errorf("unknown user: found=%v, err=%v; want not found without an error", ok, err)
	}
	if _, err := users.Create(ctx, "alice", []byte("$2a$04$other")); !errors.Is(err, domain.ErrUserExists) {
		t.Errorf("duplicate Create error = %v, want ErrUserExists", err)
	}
	if found, _, _ := users.FindByUsername(ctx, "alice"); string(found.PasswordHash) != "$2a$04$hash" {
		t.Error("a duplicate registration replaced the stored password hash")
	}
}

func TestConcurrentRegistrationsOfOneNameCreateOneUser(t *testing.T) {
	users := pg.NewUsers(openMigrated(t))
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		created int
		exists  int
	)
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := users.Create(context.Background(), "alice", []byte("$2a$04$hash"))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				created++
			case errors.Is(err, domain.ErrUserExists):
				exists++
			default:
				t.Errorf("Create: %v", err)
			}
		}()
	}
	wg.Wait()
	if created != 1 || exists != 9 {
		t.Errorf("created = %d, exists = %d; want 1 and 9", created, exists)
	}
}

func TestSchemaConstraints(t *testing.T) {
	pool := openMigrated(t)
	for _, tc := range []struct{ name, username, hash string }{
		{name: "short username", username: "ab", hash: "$2a$04$hash"},
		{name: "empty hash", username: "alice", hash: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := pool.Exec(`INSERT INTO users (username, password_hash) VALUES ($1, $2)`, tc.username, tc.hash); err == nil {
				t.Error("insert succeeded, want a CHECK violation")
			}
		})
	}
}
