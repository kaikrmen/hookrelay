package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// Destination is a receiver that gets every event of its source.
type Destination struct {
	ID        string    `json:"id"`
	Source    string    `json:"source"`
	Name      string    `json:"name"`
	URL       string    `json:"url"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *Store) CreateSource(ctx context.Context, name, secret string) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO sources (name, secret) VALUES ($1, $2)`, name, s.box.Seal(secret))
	if hasCode(err, codeUniqueViolation) {
		return ErrExists
	}
	return err
}

func (s *Store) SourceSecret(ctx context.Context, name string) (string, error) {
	return s.secret(ctx, `SELECT secret FROM sources WHERE name = $1`, name)
}

func (s *Store) CreateDestination(ctx context.Context, d Destination, secret string) (Destination, error) {
	err := s.pool.QueryRow(ctx, `
		INSERT INTO destinations (source, name, url, secret) VALUES ($1, $2, $3, $4)
		RETURNING id::text, created_at`,
		d.Source, d.Name, d.URL, s.box.Seal(secret)).Scan(&d.ID, &d.CreatedAt)
	switch {
	case hasCode(err, codeUniqueViolation):
		return Destination{}, ErrExists
	case hasCode(err, codeForeignKeyViolation):
		return Destination{}, ErrNotFound
	}
	return d, err
}

func (s *Store) DestinationSecret(ctx context.Context, source, name string) (string, error) {
	return s.secret(ctx, `SELECT secret FROM destinations WHERE source = $1 AND name = $2`, source, name)
}

func (s *Store) Destinations(ctx context.Context) ([]Destination, error) {
	rows, err := s.pool.Query(ctx, `SELECT id::text, source, name, url, created_at FROM destinations ORDER BY source, name`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Destination])
}

// SetDestinationURL moves an existing destination, keeping its secret.
func (s *Store) SetDestinationURL(ctx context.Context, source, name, url string) error {
	_, err := s.pool.Exec(ctx, `UPDATE destinations SET url = $3 WHERE source = $1 AND name = $2`, source, name, url)
	return err
}

// DeleteDestination also removes the destination's delivery history.
func (s *Store) DeleteDestination(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM destinations WHERE id = $1`, id)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

func (s *Store) secret(ctx context.Context, query string, args ...any) (string, error) {
	var sealed []byte
	err := s.pool.QueryRow(ctx, query, args...).Scan(&sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	return s.box.Open(sealed)
}
