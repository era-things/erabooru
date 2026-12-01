package db

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	schemaLock        int64 = 731926484
	mainSchemaVersion       = 6
)

//go:embed schema.sql
var schemaSQL string

//go:embed upgrade_from_main.sql
var upgradeFromMainSQL string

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
	var incompatible, hasVersion bool
	if err := tx.QueryRow(ctx, `
SELECT to_regclass(format('%I.media', current_schema())) IS NOT NULL AND NOT EXISTS (
 SELECT 1 FROM pg_attribute WHERE attrelid=to_regclass(format('%I.media', current_schema()))
 AND attname='generation' AND NOT attisdropped
), to_regclass(format('%I.schema_version', current_schema())) IS NOT NULL`).Scan(&incompatible, &hasVersion); err != nil {
		return err
	}
	if incompatible {
		return errors.New("database uses the previous schema; reset the PostgreSQL volume before starting this version")
	}
	var version int
	if hasVersion {
		if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT version FROM schema_version WHERE singleton), 0)`).Scan(&version); err != nil {
			return err
		}
	}
	if version != 0 && version != mainSchemaVersion && version != currentSchemaVersion {
		return fmt.Errorf("unsupported schema version %d; reset the PostgreSQL volume before starting this version", version)
	}
	if version < currentSchemaVersion {
		// Statistics workers acquire their lock before touching the migrated tables.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, tagStatisticsWorkerLock); err != nil {
			return err
		}
		if version == mainSchemaVersion {
			if _, err := tx.Exec(ctx, upgradeFromMainSQL); err != nil {
				return err
			}
		}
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
	}
	var initialized bool
	if err := tx.QueryRow(ctx, `SELECT initialized FROM tag_statistics_state`).Scan(&initialized); err != nil {
		return err
	}
	if !initialized {
		return rebuildTagStatisticsTx(ctx, tx)
	}
	return nil
}
