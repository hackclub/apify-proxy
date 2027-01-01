// Package store owns the Postgres connection, migrations and shared queries.
package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hackclub/apify-proxy/migrations"
)

var (
	// ErrNotFound reports a missing row.
	ErrNotFound = errors.New("not found")
	// ErrConflict reports a violated uniqueness rule.
	ErrConflict = errors.New("already exists")
)

// Store wraps the connection pool.
type Store struct {
	Pool *pgxpool.Pool
}

// DB is the part of a pool or a transaction that queries need.
type DB interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Open connects and checks the connection.
func Open(ctx context.Context, url string) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		// The parser error can quote the connection string.
		return nil, errors.New("DATABASE_URL is not a valid Postgres connection string")
	}
	cfg.ConnConfig.RuntimeParams["timezone"] = "UTC"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect to Postgres: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect to Postgres: %w", err)
	}
	return &Store{Pool: pool}, nil
}

// Close releases every connection.
func (s *Store) Close() { s.Pool.Close() }

// InTx runs f in one transaction.
func (s *Store) InTx(ctx context.Context, f func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.Pool, f)
}

// Migrate applies the embedded migrations.
func (s *Store) Migrate(ctx context.Context) ([]string, error) {
	return s.MigrateFS(ctx, migrations.FS)
}

// Pending lists the embedded migrations that the database does not have yet.
func (s *Store) Pending(ctx context.Context) ([]string, error) {
	names, err := fs.Glob(migrations.FS, "*.up.sql")
	if err != nil {
		return nil, err
	}
	var exists bool
	if err := s.Pool.QueryRow(ctx, "SELECT to_regclass('schema_migrations') IS NOT NULL").Scan(&exists); err != nil {
		return nil, err
	}
	have := map[string]bool{}
	if exists {
		rows, err := s.Pool.Query(ctx, "SELECT version FROM schema_migrations")
		if err != nil {
			return nil, err
		}
		versions, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, err
		}
		for _, v := range versions {
			have[v] = true
		}
	}
	var pending []string
	for _, name := range names {
		if v := strings.TrimSuffix(name, ".up.sql"); !have[v] {
			pending = append(pending, v)
		}
	}
	sort.Strings(pending)
	return pending, nil
}

// migrationLock is an arbitrary advisory lock key for this service.
const migrationLock = 7_216_044_901

// MigrateFS applies each pending *.up.sql file in name order and returns the
// versions it applied. Other files are ignored. Everything runs in one
// transaction under a lock, so a failure leaves the schema as it was.
func (s *Store) MigrateFS(ctx context.Context, files fs.FS) ([]string, error) {
	names, err := fs.Glob(files, "*.up.sql")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	var applied []string
	err = s.InTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", int64(migrationLock)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
			version text PRIMARY KEY, checksum text NOT NULL, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
			return err
		}
		for _, name := range names {
			version := strings.TrimSuffix(name, ".up.sql")
			body, err := fs.ReadFile(files, name)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(body)
			checksum := hex.EncodeToString(sum[:])
			var have string
			err = tx.QueryRow(ctx, "SELECT checksum FROM schema_migrations WHERE version = $1", version).Scan(&have)
			if err == nil {
				if have != checksum {
					return fmt.Errorf("migration %s changed after it was applied", version)
				}
				continue
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			// Without arguments pgx uses the simple protocol, which allows
			// several statements in one file.
			if _, err := tx.Exec(ctx, string(body)); err != nil {
				return fmt.Errorf("migration %s: %w", version, err)
			}
			if _, err := tx.Exec(ctx, "INSERT INTO schema_migrations (version, checksum) VALUES ($1, $2)", version, checksum); err != nil {
				return err
			}
			applied = append(applied, version)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return applied, nil
}

// Translate maps driver errors to the package errors.
func Translate(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if pg, ok := errors.AsType[*pgconn.PgError](err); ok {
		switch pg.Code {
		case "23505":
			return ErrConflict
		case "22P02": // malformed uuid
			return ErrNotFound
		}
	}
	return err
}
