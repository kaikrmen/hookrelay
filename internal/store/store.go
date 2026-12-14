// Package store is the only package that talks to PostgreSQL. Every deadline is
// computed with the database clock, so instances do not need synchronised time.
package store

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kaikrmen/hookrelay/internal/secretbox"
)

//go:embed schema.sql
var schema string

// Any fixed number works, as long as nothing else in the database uses it.
const migrationLock = 7205759403

var (
	ErrNotFound = errors.New("not found")
	ErrExists   = errors.New("already exists")
)

type Store struct {
	pool *pgxpool.Pool
	box  secretbox.Box
}

// Open connects and applies the schema.
func Open(ctx context.Context, databaseURL string, maxConns int32, box secretbox.Box) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, errors.New("DATABASE_URL is not a valid connection string")
	}
	cfg.MaxConns = maxConns
	cfg.MaxConnIdleTime = time.Minute
	// A pooler in transaction mode may run each transaction on a different server
	// connection, so a named prepared statement can vanish between two queries.
	// This mode sends every query with an unnamed statement in one round trip.
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	s := &Store{pool: pool, box: box}
	if err := s.migrate(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	return s, nil
}

func (s *Store) Close() { s.pool.Close() }

func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// migrate takes a lock that belongs to the transaction. A session lock could be
// released on the wrong connection behind a transaction-mode pooler.
func (s *Store) migrate(ctx context.Context) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, migrationLock); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, schema)
		return err
	})
}

func hasCode(err error, code string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == code
}

const (
	codeUniqueViolation     = "23505"
	codeForeignKeyViolation = "23503"
)
