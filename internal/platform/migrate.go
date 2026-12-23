package platform

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"

	"github.com/Luffy-nani/tomato-dispatch/migrations"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

const migrationAdvisoryLock int64 = 0x544f4d41544f

func RunMigrations(ctx context.Context, databaseURL string) (int64, error) {
	db, err := sql.Open("pgx", databaseURL)
	if err != nil {
		return 0, fmt.Errorf("open migration database: %w", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(4)

	lockConn, err := db.Conn(ctx)
	if err != nil {
		return 0, fmt.Errorf("open migration lock connection: %w", err)
	}
	defer lockConn.Close()

	// A session-scoped advisory lock serializes startup migrations across instances.
	if _, err := lockConn.ExecContext(ctx, "SELECT pg_advisory_lock($1)", migrationAdvisoryLock); err != nil {
		return 0, fmt.Errorf("acquire migration advisory lock: %w", err)
	}
	defer func() {
		_, _ = lockConn.ExecContext(context.Background(), "SELECT pg_advisory_unlock($1)", migrationAdvisoryLock)
	}()

	if err := goose.SetDialect("postgres"); err != nil {
		return 0, fmt.Errorf("configure migration dialect: %w", err)
	}
	goose.SetBaseFS(migrations.Files)
	if err := goose.UpContext(ctx, db, "."); err != nil {
		return 0, fmt.Errorf("apply database migrations: %w", err)
	}

	version, err := goose.GetDBVersionContext(ctx, db)
	if err != nil {
		return 0, fmt.Errorf("read database migration version: %w", err)
	}
	slog.Info("database migrations applied", "version", version)
	return version, nil
}

func GetMigrationVersion(ctx context.Context, databaseURL string) (int64, error) {
	db, err := sql.Open("pgx", databaseURL)
	if err != nil {
		return 0, fmt.Errorf("open migration database: %w", err)
	}
	defer db.Close()
	if err := goose.SetDialect("postgres"); err != nil {
		return 0, fmt.Errorf("configure migration dialect: %w", err)
	}
	version, err := goose.GetDBVersionContext(ctx, db)
	if err != nil {
		return 0, fmt.Errorf("read database migration version: %w", err)
	}
	return version, nil
}
