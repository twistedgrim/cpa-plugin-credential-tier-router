package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

const legacyPluginState = `{"settings":{"strategy":"balanced"},"quota":{"a":{"remaining":80,"status":"ready"}},"history":[{"summary":"synthetic prior run"}]}`

func legacyStateFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte(legacyPluginState), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREDENTIAL_TIER_ROUTER_STATE_PATH", path)
	return path
}

func checkFileUnchanged(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(raw, []byte(legacyPluginState)) {
		t.Fatalf("legacy file changed: %v", err)
	}
}

func TestFileBackendLegacyCompatibility(t *testing.T) {
	path := legacyStateFile(t)
	r := newRuntime(&fakeHost{})
	t.Cleanup(r.shutdown)
	if r.postgres != nil || r.storeErr != nil {
		t.Fatal("file storage is not the default")
	}
	seed := defaultSettings()
	seed.Strategy = strategyManual
	if err := r.configure(t.Context(), seed); err != nil {
		t.Fatal(err)
	}
	state, err := (stateStore{path: path}).load()
	if err != nil {
		t.Fatal(err)
	}
	if state.Settings.Strategy != strategyRotate || state.Settings.Codex5hPrimaryMin != 50 ||
		state.Quota["a"].Remaining == nil || *state.Quota["a"].Remaining != 80 || len(state.History) != 1 {
		t.Fatal("legacy state or defaults were lost")
	}
}

func TestPostgresConfigRejectsPartialOptIn(t *testing.T) {
	path := legacyStateFile(t)
	t.Setenv(postgresDSNEnv, "")
	t.Setenv(postgresSchemaEnv, "plugin_test")
	r := newRuntime(&fakeHost{})
	t.Cleanup(r.shutdown)
	if err := r.configure(t.Context(), defaultSettings()); err == nil || !strings.Contains(err.Error(), postgresDSNEnv) {
		t.Fatalf("partial opt-in accepted: %v", err)
	}
	if err := r.updateSettings(t.Context(), defaultSettings()); err == nil {
		t.Fatal("unconfigured store accepted settings")
	}
	checkFileUnchanged(t, path)
}

func postgresIntegrationEnv(t *testing.T, schema string) *pgx.Conn {
	t.Helper()
	dsn := os.Getenv("CREDENTIAL_TIER_ROUTER_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("run bash scripts/test-postgres.sh for disposable Docker integration tests")
	}
	t.Setenv(postgresDSNEnv, dsn)
	t.Setenv(postgresSchemaEnv, schema)
	db, err := pgx.Connect(t.Context(), os.Getenv("CREDENTIAL_TIER_ROUTER_TEST_ADMIN_DSN"))
	if err != nil {
		t.Fatal("connect with test admin DSN")
	}
	t.Cleanup(func() { _ = db.Close(context.Background()) })
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := db.Exec(t.Context(), "CREATE SCHEMA "+quoted); err != nil {
		t.Fatal(err)
	}
	ddl, err := os.ReadFile("sql/postgres.sql")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	if _, err := tx.Exec(t.Context(), "SET LOCAL search_path TO "+quoted); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), string(ddl)); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), "GRANT USAGE ON SCHEMA "+quoted+" TO tiers_runtime"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), "GRANT SELECT, INSERT, UPDATE ON plugin_state_v1 TO tiers_runtime"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	return db
}

func newSyntheticHost() *fakeHost {
	return &fakeHost{
		files:     []authFile{{Name: "synthetic.json", Provider: "codex", AuthIndex: "a"}},
		documents: map[string]authDocument{"a": {Name: "synthetic.json", JSON: json.RawMessage(`{"type":"codex","access_token":"synthetic_token"}`)}},
		responses: map[string]hostHTTPResponse{"a": {StatusCode: http.StatusOK, Body: codexResponse(codexWindow(18000, 80, 3600), weeklyWindow)}},
	}
}

func TestPostgresIntegrationImportAndRestart(t *testing.T) {
	db := postgresIntegrationEnv(t, "tiers_import")
	path := legacyStateFile(t)
	t.Setenv(postgresImportEnv, path)
	host := newSyntheticHost()
	r := newRuntime(host)
	t.Cleanup(r.shutdown)
	seed := defaultSettings()
	seed.Strategy = strategyManual
	if err := r.configure(t.Context(), seed); err != nil {
		t.Fatal(err)
	}
	if r.state.Settings.Strategy != strategyRotate || len(r.state.History) != 1 ||
		r.state.Quota["a"].Remaining == nil || *r.state.Quota["a"].Remaining != 80 {
		t.Fatal("import did not preserve legacy state")
	}
	next := defaultSettings()
	next.IntervalMinutes = 25
	if err := r.updateSettings(t.Context(), next); err != nil {
		t.Fatal(err)
	}
	if _, err := r.run(t.Context(), true, "synthetic apply"); err != nil {
		t.Fatal(err)
	}
	if len(host.saved) != 1 {
		t.Fatal("test did not exercise credential writeback")
	}
	r.shutdown()

	// Reopening a new writer session must load the persisted row, not re-import.
	second := newRuntime(newSyntheticHost())
	t.Cleanup(second.shutdown)
	if err := second.configure(t.Context(), seed); err != nil {
		t.Fatal(err)
	}
	if err := second.configure(t.Context(), seed); err != nil {
		t.Fatal(err)
	}
	state := second.state
	if state.Settings.IntervalMinutes != 25 || state.Settings.Strategy != strategyQuota ||
		len(state.History) != 2 || state.History[0].Trigger != "synthetic apply" ||
		state.Quota["a"].Remaining == nil || *state.Quota["a"].Remaining != 80 {
		t.Fatalf("durable state was not restored: %+v", state)
	}
	var exported []byte
	if err := db.QueryRow(t.Context(), `SELECT payload FROM tiers_import.plugin_state_v1 WHERE singleton`).Scan(&exported); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(exported, []byte("synthetic_token")) {
		t.Fatal("plugin state contains credential material")
	}
	rollbackPath := filepath.Join(t.TempDir(), "rollback.json")
	if err := os.WriteFile(rollbackPath, exported, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (stateStore{path: rollbackPath}).load(); err != nil {
		t.Fatalf("file backend cannot load exported state: %v", err)
	}
	checkFileUnchanged(t, path)
}

func TestPostgresIntegrationConnectionFailure(t *testing.T) {
	postgresIntegrationEnv(t, "tiers_bad_connection")
	path := legacyStateFile(t)
	dsn, err := url.Parse(os.Getenv(postgresDSNEnv))
	if err != nil {
		t.Fatal("invalid test DSN")
	}
	password := "wrong_synthetic_password"
	dsn.User = url.UserPassword(dsn.User.Username(), password)
	t.Setenv(postgresDSNEnv, dsn.String())
	r := newRuntime(newSyntheticHost())
	t.Cleanup(r.shutdown)
	response := r.handle(t.Context(), "plugin.register", nil)
	if !bytes.Contains(response, []byte("PostgreSQL plugin state unavailable: connect")) || bytes.Contains(response, []byte(password)) {
		t.Fatalf("unexpected registration envelope: %s", response)
	}
	checkManagementError(t, managementCall(t, r, http.MethodGet, "/state", nil), http.StatusInternalServerError, "Could not load credential status")
	if _, err := r.run(t.Context(), true, "should not run"); !errors.Is(err, errPostgresState) {
		t.Fatalf("probe accepted after connection failure: %v", err)
	}
	if r.done != nil {
		t.Fatal("worker started despite failed registration")
	}
	checkFileUnchanged(t, path)
}

func TestPostgresIntegrationConcurrentWriter(t *testing.T) {
	postgresIntegrationEnv(t, "tiers_concurrent")
	host := &blockedProbeHost{fakeHost: newSyntheticHost(), probing: make(chan struct{}), resume: make(chan struct{})}
	first := newRuntime(host)
	second := newRuntime(newSyntheticHost())
	t.Cleanup(first.shutdown)
	t.Cleanup(second.shutdown)
	cfg := defaultSettings()
	cfg.AutoApply = true
	if err := first.configure(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	if err := second.configure(t.Context(), cfg); !errors.Is(err, errPostgresState) || !strings.Contains(err.Error(), "writer lock held") {
		t.Fatalf("second writer was not refused: %v", err)
	}
	if second.done != nil {
		t.Fatal("contender started a scheduler")
	}
	probe := startBlockedProbe(t, first, host)
	if _, err := first.run(t.Context(), false, "concurrent preview"); !errors.Is(err, errProbeInProgress) {
		t.Fatalf("overlapping probe was not refused: %v", err)
	}
	cfg.IntervalMinutes = 30
	settingsDone := make(chan error, 1)
	go func() { settingsDone <- first.updateSettings(t.Context(), cfg) }()
	close(host.resume)
	if err := <-probe; err != nil {
		t.Fatal(err)
	}
	if err := <-settingsDone; err != nil {
		t.Fatal(err)
	}
	first.shutdown()
	if err := second.configure(t.Context(), defaultSettings()); err != nil {
		t.Fatal(err)
	}
	if second.state.Settings.IntervalMinutes != 30 || len(second.state.Quota) != 1 || len(second.state.History) != 1 {
		t.Fatal("handoff lost concurrent settings, quota or history")
	}
}

func TestPostgresIntegrationLostSession(t *testing.T) {
	db := postgresIntegrationEnv(t, "tiers_lost_session")
	path := legacyStateFile(t)
	host := &blockedProbeHost{fakeHost: newSyntheticHost(), probing: make(chan struct{}), resume: make(chan struct{})}
	first := newRuntime(host)
	second := newRuntime(newSyntheticHost())
	t.Cleanup(first.shutdown)
	t.Cleanup(second.shutdown)
	cfg := defaultSettings()
	if err := first.configure(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	probe := startBlockedProbe(t, first, host)
	var terminated bool
	if err := db.QueryRow(t.Context(), `SELECT pg_terminate_backend($1, 5000)`, first.postgres.backendPID).Scan(&terminated); err != nil || !terminated {
		t.Fatalf("terminate writer session: %v", err)
	}
	if err := second.configure(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	close(host.resume)
	if err := <-probe; !errors.Is(err, errPostgresState) {
		t.Fatalf("stale writer did not reject apply: %v", err)
	}
	if len(host.saved) != 0 || len(first.state.Quota) != 0 || len(first.state.History) != 0 {
		t.Fatal("stale writer changed credential or published undurable state")
	}
	if err := first.configure(t.Context(), cfg); !errors.Is(err, errPostgresState) {
		t.Fatalf("stale writer recovered without restart: %v", err)
	}
	checkFileUnchanged(t, path)
}

func TestPostgresIntegrationSaveFailure(t *testing.T) {
	db := postgresIntegrationEnv(t, "tiers_save_failure")
	path := legacyStateFile(t)
	r := newRuntime(newSyntheticHost())
	t.Cleanup(r.shutdown)
	seed := defaultSettings()
	seed.Strategy = strategyManual
	if err := r.configure(t.Context(), seed); err != nil {
		t.Fatal(err)
	}
	if r.state.Settings.Strategy != strategyManual || len(r.state.History) != 0 {
		t.Fatal("fresh state must use host config without reading the legacy file")
	}
	if _, err := db.Exec(t.Context(), `REVOKE UPDATE ON tiers_save_failure.plugin_state_v1 FROM tiers_runtime`); err != nil {
		t.Fatal(err)
	}
	if err := r.updateSettings(t.Context(), defaultSettings()); !errors.Is(err, errPostgresState) {
		t.Fatalf("failed settings write was accepted: %v", err)
	}
	if r.state.Settings.Strategy != strategyManual {
		t.Fatal("settings changed in memory after a failed save")
	}
	if _, err := db.Exec(t.Context(), `GRANT UPDATE ON tiers_save_failure.plugin_state_v1 TO tiers_runtime`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.run(t.Context(), true, "after save failure"); !errors.Is(err, errPostgresState) {
		t.Fatalf("failed session accepted another apply without restart: %v", err)
	}
	checkFileUnchanged(t, path)
}

func TestPostgresIntegrationQueryDeadline(t *testing.T) {
	db := postgresIntegrationEnv(t, "tiers_query_deadline")
	r := newRuntime(&fakeHost{})
	t.Cleanup(r.shutdown)
	if err := r.configure(t.Context(), defaultSettings()); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	if _, err := tx.Exec(t.Context(), `LOCK TABLE tiers_query_deadline.plugin_state_v1 IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if _, err := r.dashboard(ctx); !errors.Is(err, errPostgresState) || ctx.Err() != context.DeadlineExceeded {
		t.Fatalf("blocked state read did not stop at its deadline: %v (context %v)", err, ctx.Err())
	}
}

type blockedProbeHost struct {
	*fakeHost
	probing, resume chan struct{}
}

func (h *blockedProbeHost) httpDo(ctx context.Context, request hostHTTPRequest) (hostHTTPResponse, error) {
	close(h.probing)
	select {
	case <-h.resume:
		return h.fakeHost.httpDo(ctx, request)
	case <-ctx.Done():
		return hostHTTPResponse{}, ctx.Err()
	}
}

func startBlockedProbe(t *testing.T, r *runtime, host *blockedProbeHost) <-chan error {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		_, err := r.run(ctx, true, "blocked apply")
		done <- err
	}()
	select {
	case <-host.probing:
	case err := <-done:
		t.Fatalf("probe did not reach host: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return done
}
