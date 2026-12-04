package main

// Database migrations with goose (github.com/pressly/goose).
//
// Migration files live in ./migrations and are embedded in the binary, so the
// server upgrades its own database on start. To add a change, create the next
// numbered file, e.g. migrations/00002_add_user_email.sql:
//
//	-- +goose Up
//	ALTER TABLE users ADD COLUMN email TEXT;
//	-- +goose Down
//	ALTER TABLE users DROP COLUMN email;
//
// The goose CLI works against the same files:
//
//	goose -dir migrations sqlite3 ./data/gochat.db status

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"

	logger "github.com/hamidabdul1994/go-logger"
	"github.com/pressly/goose/v3"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

func migrate(db *sql.DB) error {
	fsys, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		return err
	}
	p, err := goose.NewProvider(goose.DialectSQLite3, db, fsys)
	if err != nil {
		return fmt.Errorf("goose: %w", err)
	}
	results, err := p.Up(context.Background())
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	for _, r := range results {
		logger.Info("migration applied", "version", r.Source.Version, "file", r.Source.Path, "took", r.Duration)
	}
	v, err := p.GetDBVersion(context.Background())
	if err == nil {
		logger.Info("database schema", "version", v)
	}
	return nil
}
