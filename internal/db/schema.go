package db

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

const schemaLock int64 = 731926484

//go:embed schema.sql
var schemaSQL string

func bootstrapSchema(ctx context.Context, cfg *pgx.ConnConfig) error {
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = conn.Close(closeCtx)
	}()
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, schemaLock); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS vector`); err != nil {
		return err
	}
	if err := migrate(ctx, tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func migrate(ctx context.Context, tx pgx.Tx) error {
	var hasVersion bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass(format('%I.schema_version', current_schema())) IS NOT NULL`).Scan(&hasVersion); err != nil {
		return err
	}
	var version int
	if hasVersion {
		if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT version FROM schema_version WHERE singleton), 0)`).Scan(&version); err != nil {
			return err
		}
	}
	switch version {
	case 0:
		if _, err := tx.Exec(ctx, schemaSQL); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO hidden_tag_filter (value) VALUES ('') ON CONFLICT DO NOTHING`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO app_settings (singleton, active_hidden_filter_id)
SELECT true, id FROM hidden_tag_filter WHERE value='' ON CONFLICT (singleton) DO NOTHING`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_version (singleton, version) VALUES (true, $1)
ON CONFLICT (singleton) DO UPDATE SET version=EXCLUDED.version`, currentSchemaVersion); err != nil {
			return err
		}
	case currentSchemaVersion:
	default:
		return fmt.Errorf("unsupported schema version %d", version)
	}
	var initialized bool
	if err := tx.QueryRow(ctx, `SELECT initialized FROM tag_statistics_state`).Scan(&initialized); err != nil {
		return err
	}
	if !initialized {
		if err := rebuildTagStatisticsTx(ctx, tx); err != nil {
			return err
		}
		return bumpTagScorerRevisionTx(ctx, tx)
	}
	return nil
}
