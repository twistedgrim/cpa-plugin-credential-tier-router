package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	postgresDSNEnv    = "CREDENTIAL_TIER_ROUTER_POSTGRES_DSN"
	postgresSchemaEnv = "CREDENTIAL_TIER_ROUTER_POSTGRES_SCHEMA"
	postgresImportEnv = "CREDENTIAL_TIER_ROUTER_POSTGRES_IMPORT"
	postgresTimeout   = 5 * time.Second
)

var (
	postgresSchemaPattern = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)
	errPostgresState      = errors.New("PostgreSQL plugin state unavailable")
)

type postgresState struct {
	dsn, schema, importPath string
	conn                    *pgx.Conn
	backendPID              uint32
	failed                  bool
}

func postgresFromEnv() (*postgresState, error) {
	dsn, dsnSet := os.LookupEnv(postgresDSNEnv)
	schema, schemaSet := os.LookupEnv(postgresSchemaEnv)
	importPath, importSet := os.LookupEnv(postgresImportEnv)
	if !dsnSet && !schemaSet && !importSet {
		return nil, nil
	}
	if strings.TrimSpace(dsn) == "" {
		return nil, fmt.Errorf("%s must be set and non-empty to use PostgreSQL state", postgresDSNEnv)
	}
	if !postgresSchemaPattern.MatchString(schema) || schema == "public" || schema == "information_schema" || strings.HasPrefix(schema, "pg_") {
		return nil, fmt.Errorf("%s must name a dedicated PostgreSQL schema (1–63 lowercase letters, digits or underscores; no leading digit)", postgresSchemaEnv)
	}
	if importSet && strings.TrimSpace(importPath) == "" {
		return nil, fmt.Errorf("%s must name a state.json file when set", postgresImportEnv)
	}
	return &postgresState{dsn: dsn, schema: schema, importPath: importPath}, nil
}

func (p *postgresState) table() string {
	return pgx.Identifier{p.schema, "plugin_state_v1"}.Sanitize()
}

// All methods are serialized by runtime.mu. Never replace a live session: if it
// dies, its lock can move to another process and the in-memory state is stale.
func (p *postgresState) open(ctx context.Context, seed settings) (state persistedState, err error) {
	config, err := pgx.ParseConfig(p.dsn)
	if err != nil {
		return state, postgresError("invalid DSN")
	}
	config.RuntimeParams["search_path"] = "pg_catalog"
	defer func() {
		if err != nil {
			p.close()
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, postgresTimeout)
	defer cancel()
	p.conn, err = pgx.ConnectConfig(ctx, config)
	if err != nil {
		return state, postgresError("connect")
	}
	key := sha256.Sum256([]byte("credential-tier-router:state:" + p.schema))
	var locked, readOnly bool
	err = p.conn.QueryRow(ctx, `SELECT pg_backend_pid(), current_setting('transaction_read_only')::boolean,
		pg_try_advisory_lock($1)`, int64(binary.BigEndian.Uint64(key[:8]))).Scan(&p.backendPID, &readOnly, &locked)
	if err != nil {
		return state, postgresError("acquire writer lock; use a direct connection")
	}
	if readOnly {
		return state, postgresError("writer requires a read-write database")
	}
	if !locked {
		return state, postgresError("writer lock held by another plugin instance")
	}

	var raw []byte
	err = p.conn.QueryRow(ctx, `SELECT payload FROM `+p.table()+` WHERE singleton AND pg_backend_pid() = $1`, p.backendPID).Scan(&raw)
	if err == nil {
		state, err = decodeState(raw)
		if err != nil {
			return state, postgresError("invalid saved state")
		}
		return state, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return state, postgresError("read state; check schema, table and permissions")
	}
	state = persistedState{Settings: seed, Quota: map[string]quotaSnapshot{}}
	if p.importPath != "" {
		raw, err = os.ReadFile(p.importPath)
		if err != nil {
			return state, postgresError("read import file")
		}
		state, err = decodeState(raw)
		if err != nil {
			return state, postgresError("invalid import state")
		}
	}
	raw, err = json.Marshal(state)
	if err != nil {
		return state, postgresError("encode initial state")
	}
	result, err := p.conn.Exec(ctx, `INSERT INTO `+p.table()+` (singleton, payload)
		SELECT true, $1::jsonb WHERE pg_backend_pid() = $2`, raw, p.backendPID)
	if err != nil || result.RowsAffected() != 1 {
		return state, postgresError("insert initial state; check session and permissions")
	}
	return state, nil
}

func (p *postgresState) check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.conn == nil || p.failed {
		return postgresError("plugin registration or restart required")
	}
	ctx, cancel := context.WithTimeout(ctx, postgresTimeout)
	defer cancel()
	var present int
	if err := p.conn.QueryRow(ctx, `SELECT 1 FROM `+p.table()+` WHERE singleton AND pg_backend_pid() = $1
		AND NOT current_setting('transaction_read_only')::boolean`, p.backendPID).Scan(&present); err != nil {
		p.failed = true
		return postgresError("cannot verify state on the writer session; restart required")
	}
	return nil
}

func (p *postgresState) save(ctx context.Context, state persistedState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.conn == nil || p.failed {
		return postgresError("plugin registration or restart required")
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return postgresError("encode state")
	}
	ctx, cancel := context.WithTimeout(ctx, postgresTimeout)
	defer cancel()
	result, err := p.conn.Exec(ctx, `UPDATE `+p.table()+` SET payload = $1::jsonb
		WHERE singleton AND pg_backend_pid() = $2`, raw, p.backendPID)
	if err == nil && result.RowsAffected() == 1 {
		return nil
	}
	p.failed = true
	return postgresError("save state failed; restart required")
}

func (p *postgresState) close() {
	if p.conn != nil {
		ctx, cancel := context.WithTimeout(context.Background(), postgresTimeout)
		defer cancel()
		_ = p.conn.Close(ctx)
		p.conn = nil
	}
}

func postgresError(operation string) error {
	// Driver errors can contain DSN details or the values rejected by PostgreSQL.
	return fmt.Errorf("%w: %s", errPostgresState, operation)
}
