// Package store implements the SQLite WAL persistence layer for the hub.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

// Sentinel errors mapped to HTTP statuses by the server.
var (
	ErrNotFound         = errors.New("not found")
	ErrConflict         = errors.New("conflict")
	ErrInvalidArgument  = errors.New("invalid argument")
	ErrInvalidCheckName = errors.New("invalid check_name")
)

// Store owns two SQLite pools: a single-connection writer and a small
// read-only pool for concurrent pagination queries.
type Store struct {
	writeDB *sql.DB
	readDB  *sql.DB
	path    string
}

const dsnPragmas = "_pragma=busy_timeout(5000)" +
	"&_pragma=journal_mode(WAL)" +
	"&_pragma=synchronous(NORMAL)" +
	"&_pragma=foreign_keys(ON)" +
	"&_pragma=cache_size(-64000)" +
	"&_pragma=temp_store(MEMORY)"

func buildDSN(path string) string {
	if path == ":memory:" {
		// Shared in-memory database so both pools see the same data.
		return "file::memory:?cache=shared&" + dsnPragmas
	}
	slash := filepath.ToSlash(path)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	return "file:" + slash + "?" + dsnPragmas
}

// Open opens (and migrates) the SQLite store at path.
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, fmt.Errorf("store: empty path")
	}
	if path != ":memory:" {
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		path = abs
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, err
		}
	}
	dsn := buildDSN(path)

	writeDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	writeDB.SetMaxOpenConns(1)
	writeDB.SetMaxIdleConns(1)
	if err := writeDB.Ping(); err != nil {
		writeDB.Close()
		return nil, err
	}

	st := &Store{writeDB: writeDB, path: path}
	if err := st.migrate(context.Background()); err != nil {
		writeDB.Close()
		return nil, err
	}

	readDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		writeDB.Close()
		return nil, err
	}
	readDB.SetMaxOpenConns(4)
	readDB.SetMaxIdleConns(4)
	if err := readDB.Ping(); err != nil {
		readDB.Close()
		writeDB.Close()
		return nil, err
	}
	st.readDB = readDB
	return st, nil
}

// Close closes both connection pools.
func (s *Store) Close() error {
	var first error
	if s.readDB != nil {
		if err := s.readDB.Close(); err != nil && first == nil {
			first = err
		}
	}
	if s.writeDB != nil {
		if err := s.writeDB.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// Path returns the database file path.
func (s *Store) Path() string { return s.path }

// WriteDB exposes the writer for tests and maintenance tasks.
func (s *Store) WriteDB() *sql.DB { return s.writeDB }

// ReadDB exposes the reader pool for tests.
func (s *Store) ReadDB() *sql.DB { return s.readDB }

// closeRows is a tiny helper to always close rows.
func closeRows(rows *sql.Rows) {
	if rows != nil {
		_ = rows.Close()
	}
}

// isUniqueConstraint reports whether err is a SQLite unique constraint error.
func isUniqueConstraint(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") || strings.Contains(msg, "constraint failed")
}
