package testpostgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// Schema is one uniquely named PostgreSQL schema created for an isolated test.
// It uses the database handle supplied to NewSchema and can be removed with
// Drop. The caller remains responsible for closing the database handle.
type Schema struct {
	Name string
	db   *sql.DB
}

// NewSchema creates a unique schema in db. The prefix is restricted to a
// PostgreSQL identifier prefix and is followed by random hexadecimal bytes.
// A typical test should defer schema.Drop(ctx) after this function succeeds.
func NewSchema(ctx context.Context, db *sql.DB, prefix string) (*Schema, error) {
	if db == nil {
		return nil, errors.New("schema database handle is required")
	}
	name, err := NewSchemaName(prefix)
	if err != nil {
		return nil, err
	}
	quoted, err := QuoteIdentifier(name)
	if err != nil {
		return nil, err
	}
	if _, err := db.ExecContext(ctx, "CREATE SCHEMA "+quoted); err != nil {
		return nil, fmt.Errorf("creating test schema: %w", err)
	}
	return &Schema{Name: name, db: db}, nil
}

// NewSchemaName returns a collision-resistant schema name without contacting
// PostgreSQL. The prefix must contain only letters, digits, and underscores and
// must start with a letter or underscore.
func NewSchemaName(prefix string) (string, error) {
	if prefix == "" {
		prefix = "testpostgres_test"
	}
	if len(prefix) > 40 {
		return "", errors.New("schema prefix is too long")
	}
	for index, char := range prefix {
		if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') || char == '_' || (index > 0 && char >= '0' && char <= '9') {
			continue
		}
		return "", fmt.Errorf("schema prefix contains invalid character %q", char)
	}
	var token [12]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", fmt.Errorf("generating schema name: %w", err)
	}
	return prefix + "_" + hex.EncodeToString(token[:]), nil
}

// QuoteIdentifier quotes one PostgreSQL identifier safely for use in a SQL
// statement. It does not validate whether the identifier exists.
func QuoteIdentifier(identifier string) (string, error) {
	if identifier == "" || strings.ContainsRune(identifier, '\x00') {
		return "", errors.New("PostgreSQL identifier must be non-empty and contain no NUL")
	}
	return `"` + strings.ReplaceAll(identifier, `"`, `""`) + `"`, nil
}

// Drop removes the schema and all objects in it. It is safe to call more than
// once. A Schema created by NewSchema is tied to its original database handle.
func (s *Schema) Drop(ctx context.Context) error {
	if s == nil || s.db == nil || s.Name == "" {
		return errors.New("schema is not initialized")
	}
	quoted, err := QuoteIdentifier(s.Name)
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, "DROP SCHEMA IF EXISTS "+quoted+" CASCADE"); err != nil {
		return fmt.Errorf("dropping test schema: %w", err)
	}
	s.db = nil
	return nil
}

// SearchPathSetter is implemented by *sql.DB and *sql.Tx. It allows a test to
// apply a schema-local search_path on either a pool or a transaction.
type SearchPathSetter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// SetSearchPath sets the session or transaction search_path to this schema.
// Use a transaction implementation to make the setting disappear at rollback.
func (s *Schema) SetSearchPath(ctx context.Context, setter SearchPathSetter) error {
	if s == nil || s.Name == "" {
		return errors.New("schema is not initialized")
	}
	if setter == nil {
		return errors.New("schema search-path setter is required")
	}
	quoted, err := QuoteIdentifier(s.Name)
	if err != nil {
		return err
	}
	if _, err := setter.ExecContext(ctx, "SET search_path TO "+quoted); err != nil {
		return fmt.Errorf("setting test schema search_path: %w", err)
	}
	return nil
}
