package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/url"
	"os/user"
	"slices"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/platform"
	"github.com/superduck-ai/yourbatis"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
)

var (
	ErrNotFound                       = platform.ErrNotFound
	ErrInvalidState                   = errors.New("invalid state")
	ErrSessionInputPaused             = errors.New("session input is paused; resolve pending tools or budget first")
	ErrSessionInterruptTargetInvalid  = errors.New("interrupt target is terminated or invalid")
	ErrSessionInputConflict           = errors.New("session cannot accept input")
	ErrSessionToolUseNotPending       = fmt.Errorf("%w: tool use is not pending", ErrSessionInputConflict)
	ErrSessionToolConfirmationInvalid = errors.New("tool confirmation requires a pending ask event")
	ErrInvalidCursor                  = errors.New("invalid page cursor")
	ErrPreconditionFailed             = errors.New("precondition failed")
	ErrConsoleIdentityNotFound        = errors.New("console identity not found")
	ErrConsoleIdentityDisabled        = errors.New("console identity disabled")
	ErrDuplicate                      = errors.New("duplicate")
	ErrVersionConflict                = errors.New("version conflict")
	ErrIncompleteSecretEnvelope       = errors.New("incomplete vault credential secret envelope")
	ErrWorkerEpochMismatch            = errors.New("worker epoch mismatch")
	ErrWorkerNotRegistered            = errors.New("worker not registered")
	ErrWorkerLeaseExpired             = errors.New("worker lease expired")
	ErrStorageLimitExceeded           = errors.New("storage limit exceeded")
	ErrStorageUsageUnderflow          = errors.New("storage usage underflow")
	ErrLimitExceeded                  = errors.New("limit exceeded")
	ErrFileInUse                      = errors.New("file is in use")
	ErrFileReferenceNotFound          = errors.New("file reference not found")
	ErrStaleSchedule                  = errors.New("stale deployment schedule")
	ErrWorkspaceArchived              = errors.New("workspace archived")
)

type DB struct {
	pool              *pgxpool.Pool
	riverPool         *pgxpool.Pool
	riverSQLDB        *sql.DB
	riverDB           *DB
	listenerPool      *pgxpool.Pool
	mapperDB          *yourbatis.DB
	runtimeUSDPerHour *big.Rat
}

type APIKey struct {
	UUID                uuid.UUID
	ExternalID          string
	OrganizationUUID    uuid.UUID
	WorkspaceUUID       uuid.UUID
	WorkspaceExternalID string
	WorkspaceArchivedAt *time.Time
	RuntimeUserUUID     string
}

type foreignKeyRow struct {
	Table string `db:"table_name"`
	Name  string `db:"constraint_name"`
}

const (
	maintenanceRoleExistsQuery     = `select exists(select 1 from pg_roles where rolname = $1)`
	maintenanceDatabaseExistsQuery = `
		select exists(select 1 from pg_database where datname = $1)
	`
	idColumnDataTypeQuery = `
		select coalesce((
			select data_type
			from information_schema.columns
			where table_schema = current_schema()
				and table_name = $1
				and column_name = 'id'
		), '')
	`
	legacyTableExistsQuery = `select to_regclass($1) is not null`
)

func OpenExisting(ctx context.Context, cfg config.Config, logger *slog.Logger) (*DB, error) {
	pool, err := openPool(ctx, cfg.Database.URL, cliDBPoolDefaults)
	if err != nil {
		return nil, err
	}
	return newDB(pool, logger), nil
}

func Open(ctx context.Context, cfg config.Config, logger *slog.Logger) (*DB, error) {
	return openWithDefaults(ctx, cfg, logger, cliDBPoolDefaults)
}

func OpenServer(ctx context.Context, cfg config.Config, logger *slog.Logger) (*DB, error) {
	database, err := openWithDefaults(ctx, cfg, logger, applyServerDatabaseConfig(serverDBPoolDefaults, cfg.Database))
	if err != nil {
		return nil, err
	}
	riverPool, err := openPool(ctx, cfg.Database.URL, applyRiverDatabaseConfig(serverRiverPoolDefaults, cfg.Database))
	if err != nil {
		database.Close()
		return nil, fmt.Errorf("connect river database pool: %w", err)
	}
	listenerPool, err := openPool(ctx, cfg.Database.URL, applyListenerDatabaseConfig(serverListenerPoolDefaults, cfg.Database))
	if err != nil {
		riverPool.Close()
		database.Close()
		return nil, fmt.Errorf("connect listener database pool: %w", err)
	}
	database.riverPool = riverPool
	database.riverSQLDB = newStandardDB(riverPool)
	database.riverDB = NewWithSQLDB(database.riverSQLDB, logger)
	if database.runtimeUSDPerHour != nil {
		database.riverDB.runtimeUSDPerHour = new(big.Rat).Set(database.runtimeUSDPerHour)
	}
	database.listenerPool = listenerPool
	return database, nil
}

func openWithDefaults(ctx context.Context, cfg config.Config, logger *slog.Logger, defaults poolDefaults) (*DB, error) {
	poolCfg, err := parsePoolConfig(cfg.Database.URL, defaults)
	if err != nil {
		return nil, err
	}
	pool, err := openPoolWithConfig(ctx, poolCfg)
	if err == nil {
		return openRuntimeDB(newDB(pool, logger), cfg), nil
	}

	if bootstrapErr := EnsureDatabase(ctx, cfg.Database.URL); bootstrapErr != nil {
		return nil, fmt.Errorf("connect database: %w; bootstrap database: %v", err, bootstrapErr)
	}

	pool, err = openPoolWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("connect database after bootstrap: %w", err)
	}
	return openRuntimeDB(newDB(pool, logger), cfg), nil
}

func openRuntimeDB(database *DB, cfg config.Config) *DB {
	rate, err := cfg.RuntimeCost.HourlyUSD()
	if err == nil {
		database.SetRuntimeUSDPerHour(rate)
	}
	return database
}

func (d *DB) SetRuntimeUSDPerHour(rate *big.Rat) {
	if d == nil || rate == nil || rate.Sign() <= 0 {
		return
	}
	d.runtimeUSDPerHour = new(big.Rat).Set(rate)
	if d.riverDB != nil {
		d.riverDB.runtimeUSDPerHour = new(big.Rat).Set(rate)
	}
}

func (d *DB) RuntimeUSDPerHour() *big.Rat {
	if d == nil || d.runtimeUSDPerHour == nil || d.runtimeUSDPerHour.Sign() <= 0 {
		return nil
	}
	return new(big.Rat).Set(d.runtimeUSDPerHour)
}

func NewWithSQLDB(sqlDB *sql.DB, logger *slog.Logger) *DB {
	mapperDB := yourbatis.NewDB(
		sqlDB,
		yourbatis.DialectPostgres,
		yourbatis.WithDatabaseID("postgres"),
		yourbatis.WithLogger(newStatementLogger(logging.LoggerOrDefault(logger))),
	)
	return &DB{
		mapperDB: mapperDB,
	}
}

func newDB(pool *pgxpool.Pool, logger *slog.Logger) *DB {
	database := NewWithSQLDB(newStandardDB(pool), logger)
	database.pool = pool
	return database
}

func newStandardDB(pool *pgxpool.Pool) *sql.DB {
	// OpenDBFromPool 会把 database/sql 的 MaxIdleConns 固定为 0，避免包装层长期占住
	// pgxpool 连接；最大连接数与连接寿命继续由上面的唯一 pgxpool 约束。
	return stdlib.OpenDBFromPool(pool)
}

type poolDefaults struct {
	maxConns                        int32
	minConns                        int32
	statementTimeout                time.Duration
	lockTimeout                     time.Duration
	idleInTransactionSessionTimeout time.Duration
	forceStatementTimeout           bool
	ignoreDSNPoolBounds             bool
}

const (
	DefaultRiverMaxConns         = 16
	defaultPoolHealthCheckPeriod = 30 * time.Second
	defaultPoolMaxConnLifetime   = 30 * time.Minute
	defaultPoolMaxConnIdleTime   = 5 * time.Minute
	defaultMigrationLockTimeout  = 5 * time.Second
)

var (
	serverDBPoolDefaults = poolDefaults{
		maxConns:                        48,
		minConns:                        4,
		statementTimeout:                30 * time.Second,
		lockTimeout:                     5 * time.Second,
		idleInTransactionSessionTimeout: 30 * time.Second,
	}
	serverRiverPoolDefaults = poolDefaults{
		maxConns:                        DefaultRiverMaxConns,
		minConns:                        2,
		statementTimeout:                60 * time.Second,
		lockTimeout:                     5 * time.Second,
		idleInTransactionSessionTimeout: 30 * time.Second,
		ignoreDSNPoolBounds:             true,
	}
	serverListenerPoolDefaults = poolDefaults{
		maxConns:                        2,
		minConns:                        0,
		statementTimeout:                0,
		lockTimeout:                     5 * time.Second,
		idleInTransactionSessionTimeout: 30 * time.Second,
		forceStatementTimeout:           true,
		ignoreDSNPoolBounds:             true,
	}
	cliDBPoolDefaults = poolDefaults{
		maxConns:                        4,
		minConns:                        0,
		statementTimeout:                30 * time.Second,
		lockTimeout:                     5 * time.Second,
		idleInTransactionSessionTimeout: 30 * time.Second,
	}
)

func applyDatabaseTimeouts(defaults *poolDefaults, cfg config.DatabaseConfig, applyStatement bool) {
	if applyStatement && cfg.StatementTimeout != 0 {
		defaults.statementTimeout = cfg.StatementTimeout
	}
	if cfg.LockTimeout != 0 {
		defaults.lockTimeout = cfg.LockTimeout
	}
	if cfg.IdleInTransactionSessionTimeout != 0 {
		defaults.idleInTransactionSessionTimeout = cfg.IdleInTransactionSessionTimeout
	}
}

func applyServerDatabaseConfig(defaults poolDefaults, cfg config.DatabaseConfig) poolDefaults {
	if cfg.MaxConns != 0 {
		defaults.maxConns = cfg.MaxConns
	}
	if cfg.MinConns != nil {
		defaults.minConns = *cfg.MinConns
	}
	applyDatabaseTimeouts(&defaults, cfg, true)
	return defaults
}

func applyRiverDatabaseConfig(defaults poolDefaults, cfg config.DatabaseConfig) poolDefaults {
	if cfg.RiverMaxConns != 0 {
		defaults.maxConns = cfg.RiverMaxConns
	}
	if cfg.RiverMinConns != nil {
		defaults.minConns = *cfg.RiverMinConns
	}
	applyDatabaseTimeouts(&defaults, cfg, false)
	return defaults
}

func applyListenerDatabaseConfig(defaults poolDefaults, cfg config.DatabaseConfig) poolDefaults {
	if cfg.ListenerMaxConns != 0 {
		defaults.maxConns = cfg.ListenerMaxConns
	}
	applyDatabaseTimeouts(&defaults, cfg, false)
	return defaults
}

func validatePoolDefaults(defaults poolDefaults) error {
	if defaults.maxConns <= 0 {
		return fmt.Errorf("invalid database pool config: pool_max_conns (%d) must be > 0", defaults.maxConns)
	}
	if defaults.minConns < 0 {
		return fmt.Errorf("invalid database pool config: pool_min_conns (%d) must be >= 0", defaults.minConns)
	}
	if defaults.minConns > defaults.maxConns {
		return fmt.Errorf("invalid database pool config: pool_min_conns (%d) exceeds pool_max_conns (%d)", defaults.minConns, defaults.maxConns)
	}
	for _, timeout := range []struct {
		name string
		val  time.Duration
	}{
		{"statement_timeout", defaults.statementTimeout},
		{"lock_timeout", defaults.lockTimeout},
		{"idle_in_transaction_session_timeout", defaults.idleInTransactionSessionTimeout},
	} {
		if timeout.val < 0 {
			return fmt.Errorf("invalid database pool config: %s (%s) must be >= 0", timeout.name, timeout.val)
		}
		if timeout.val > 0 && timeout.val < time.Millisecond {
			return fmt.Errorf("invalid database pool config: %s (%s) must be at least 1ms", timeout.name, timeout.val)
		}
	}
	return nil
}

func parsePoolConfig(databaseURL string, defaults poolDefaults) (*pgxpool.Config, error) {
	if err := validatePoolDefaults(defaults); err != nil {
		return nil, err
	}
	poolCfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	if defaults.ignoreDSNPoolBounds {
		poolCfg.MaxConns = defaults.maxConns
		poolCfg.MinConns = min(defaults.minConns, poolCfg.MaxConns)
		poolCfg.MinIdleConns = 0
	} else {
		if !hasPoolParam(databaseURL, "pool_max_conns") {
			poolCfg.MaxConns = defaults.maxConns
		}
		if !hasPoolParam(databaseURL, "pool_min_conns") {
			poolCfg.MinConns = min(defaults.minConns, poolCfg.MaxConns)
		}
	}
	if !hasPoolParam(databaseURL, "pool_health_check_period") {
		poolCfg.HealthCheckPeriod = defaultPoolHealthCheckPeriod
	}
	if !hasPoolParam(databaseURL, "pool_max_conn_lifetime") {
		poolCfg.MaxConnLifetime = defaultPoolMaxConnLifetime
	}
	if !hasPoolParam(databaseURL, "pool_max_conn_idle_time") {
		poolCfg.MaxConnIdleTime = defaultPoolMaxConnIdleTime
	}
	for _, bound := range []struct {
		name string
		val  int32
	}{{"pool_min_conns", poolCfg.MinConns}, {"pool_min_idle_conns", poolCfg.MinIdleConns}} {
		if bound.val < 0 {
			return nil, fmt.Errorf("invalid database pool config: %s (%d) must be >= 0", bound.name, bound.val)
		}
		if bound.val > poolCfg.MaxConns {
			return nil, fmt.Errorf("invalid database pool config: %s (%d) exceeds pool_max_conns (%d)", bound.name, bound.val, poolCfg.MaxConns)
		}
	}
	applySessionTimeouts(poolCfg, defaults)
	return poolCfg, nil
}

func applySessionTimeouts(poolCfg *pgxpool.Config, defaults poolDefaults) {
	if poolCfg.ConnConfig.RuntimeParams == nil {
		poolCfg.ConnConfig.RuntimeParams = make(map[string]string)
	}
	params := poolCfg.ConnConfig.RuntimeParams
	if defaults.forceStatementTimeout {
		params["statement_timeout"] = formatTimeoutMillis(defaults.statementTimeout)
	} else if defaults.statementTimeout > 0 && !hasRuntimeParam(params, "statement_timeout") {
		params["statement_timeout"] = formatTimeoutMillis(defaults.statementTimeout)
	}
	if defaults.lockTimeout > 0 && !hasRuntimeParam(params, "lock_timeout") {
		params["lock_timeout"] = formatTimeoutMillis(defaults.lockTimeout)
	}
	if defaults.idleInTransactionSessionTimeout > 0 && !hasRuntimeParam(params, "idle_in_transaction_session_timeout") {
		params["idle_in_transaction_session_timeout"] = formatTimeoutMillis(defaults.idleInTransactionSessionTimeout)
	}
}

func formatTimeoutMillis(d time.Duration) string {
	if d <= 0 {
		return "0"
	}
	return strconv.FormatInt(d.Milliseconds(), 10)
}

func hasRuntimeParam(params map[string]string, key string) bool {
	if _, ok := params[key]; ok {
		return true
	}
	options, ok := params["options"]
	if !ok {
		return false
	}
	fields := strings.Fields(options)
	prefix := key + "="
	for i, field := range fields {
		if strings.HasPrefix(field, "--") && strings.HasPrefix(field[2:], prefix) {
			return true
		}
		if field == "-c" && i+1 < len(fields) && strings.HasPrefix(fields[i+1], prefix) {
			return true
		}
		if strings.HasPrefix(field, "-c") && strings.HasPrefix(field[2:], prefix) {
			return true
		}
	}
	return false
}

func migrationPoolConfig(base *pgxpool.Config) *pgxpool.Config {
	migCfg := base.Copy()
	migCfg.MaxConns, migCfg.MinConns, migCfg.MinIdleConns = 1, 0, 0
	if migCfg.ConnConfig.RuntimeParams == nil {
		migCfg.ConnConfig.RuntimeParams = make(map[string]string)
	}
	migCfg.ConnConfig.RuntimeParams["statement_timeout"] = "0"
	migCfg.ConnConfig.RuntimeParams["lock_timeout"] = formatTimeoutMillis(defaultMigrationLockTimeout)
	migCfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = "0"
	return migCfg
}

func parseMaintenancePoolConfig(databaseURL string) (*pgxpool.Config, error) {
	poolCfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	poolCfg.MaxConns, poolCfg.MinConns, poolCfg.MinIdleConns = 1, 0, 0
	return poolCfg, nil
}

func openPool(ctx context.Context, databaseURL string, defaults poolDefaults) (*pgxpool.Pool, error) {
	poolCfg, err := parsePoolConfig(databaseURL, defaults)
	if err != nil {
		return nil, err
	}
	return openPoolWithConfig(ctx, poolCfg)
}

func openMaintenancePool(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	poolCfg, err := parseMaintenancePoolConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	return openPoolWithConfig(ctx, poolCfg)
}

func openPoolWithConfig(ctx context.Context, poolCfg *pgxpool.Config) (*pgxpool.Pool, error) {
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

func hasPoolParam(databaseURL, key string) bool {
	connCfg, err := pgx.ParseConfig(databaseURL)
	if err != nil {
		return false
	}
	_, ok := connCfg.Config.RuntimeParams[key]
	return ok
}

func (d *DB) Close() {
	if d == nil {
		return
	}
	if d.mapperDB != nil {
		_ = d.mapperDB.Close()
	}
	if d.riverSQLDB != nil {
		_ = d.riverSQLDB.Close()
	}
	if d.listenerPool != nil {
		d.listenerPool.Close()
	}
	if d.riverPool != nil {
		d.riverPool.Close()
	}
	if d.pool != nil {
		d.pool.Close()
	}
}

func (d *DB) SQLDB() *sql.DB {
	return d.mapperDB.SQLDB()
}

func (d *DB) RiverSQLDB() *sql.DB {
	if d.riverSQLDB != nil {
		return d.riverSQLDB
	}
	return d.SQLDB()
}

func (d *DB) RiverDB() *DB {
	if d == nil {
		return nil
	}
	if d.riverDB != nil {
		return d.riverDB
	}
	return d
}

func (d *DB) ListenerPool() *pgxpool.Pool {
	if d.listenerPool != nil {
		return d.listenerPool
	}
	return d.pool
}

func EnsureDatabase(ctx context.Context, databaseURL string) error {
	var candidates []string
	for _, maintenanceDB := range []string{"postgres", "template1"} {
		if candidate, err := maintenanceURL(databaseURL, maintenanceDB); err == nil && !slices.Contains(candidates, candidate) {
			candidates = append(candidates, candidate)
		}
	}
	for _, candidate := range currentUserMaintenanceURLs(databaseURL) {
		if !slices.Contains(candidates, candidate) {
			candidates = append(candidates, candidate)
		}
	}

	var errs []string
	for _, candidate := range candidates {
		if err := ensureDatabaseWithMaintenanceConnection(ctx, databaseURL, candidate); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", redactPassword(candidate), err))
			continue
		}
		return nil
	}
	return fmt.Errorf("all database bootstrap connection attempts failed: %s", strings.Join(errs, "; "))
}

func ensureDatabaseWithMaintenanceConnection(ctx context.Context, databaseURL, maintenanceDatabaseURL string) error {
	target, err := url.Parse(databaseURL)
	if err != nil {
		return fmt.Errorf("parse database URL: %w", err)
	}
	dbName := strings.TrimPrefix(target.Path, "/")
	if dbName == "" {
		return errors.New("database URL must include a database name")
	}
	role := target.User.Username()
	password, _ := target.User.Password()
	if role == "" {
		return errors.New("database URL must include a database user")
	}

	maintenancePool, err := openMaintenancePool(ctx, maintenanceDatabaseURL)
	if err != nil {
		return fmt.Errorf("connect maintenance database: %w", err)
	}
	defer maintenancePool.Close()
	maintenanceSQL := newStandardDB(maintenancePool)
	defer maintenanceSQL.Close()

	var roleExists bool
	if err := maintenanceSQL.QueryRowContext(ctx, maintenanceRoleExistsQuery, role).Scan(&roleExists); err != nil {
		return fmt.Errorf("check role: %w", err)
	}
	if !roleExists {
		if _, err := maintenanceSQL.ExecContext(ctx, fmt.Sprintf("create role %s login password %s", quoteIdent(role), quoteLiteral(password))); err != nil {
			return fmt.Errorf("create role %s: %w", role, err)
		}
	} else if password != "" {
		if _, err := maintenanceSQL.ExecContext(ctx, fmt.Sprintf("alter role %s with password %s", quoteIdent(role), quoteLiteral(password))); err != nil {
			return fmt.Errorf("alter role %s password: %w", role, err)
		}
	}

	var dbExists bool
	if err := maintenanceSQL.QueryRowContext(ctx, maintenanceDatabaseExistsQuery, dbName).Scan(&dbExists); err != nil {
		return fmt.Errorf("check database: %w", err)
	}
	if !dbExists {
		if _, err := maintenanceSQL.ExecContext(ctx, fmt.Sprintf("create database %s owner %s", quoteIdent(dbName), quoteIdent(role))); err != nil {
			return fmt.Errorf("create database %s: %w", dbName, err)
		}
	}
	return nil
}

func maintenanceURL(databaseURL, databaseName string) (string, error) {
	parsed, err := url.Parse(databaseURL)
	if err != nil {
		return "", err
	}
	parsed.Path = "/" + databaseName
	return parsed.String(), nil
}

func currentUserMaintenanceURLs(databaseURL string) []string {
	current, err := user.Current()
	if err != nil || current.Username == "" {
		return nil
	}
	parsed, err := url.Parse(databaseURL)
	if err != nil {
		return nil
	}
	parsed.User = url.User(current.Username)
	urls := make([]string, 0, 2)
	for _, dbName := range []string{"postgres", "template1"} {
		clone := *parsed
		clone.Path = "/" + dbName
		urls = append(urls, clone.String())
	}
	return urls
}

func redactPassword(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.User == nil {
		return raw
	}
	username := parsed.User.Username()
	if _, hasPassword := parsed.User.Password(); hasPassword {
		parsed.User = url.UserPassword(username, "xxxxx")
	}
	return parsed.String()
}

func idColumnDataType(ctx context.Context, database *sql.DB, table string) (string, error) {
	var dataType string
	err := database.QueryRowContext(ctx, idColumnDataTypeQuery, table).Scan(&dataType)
	return dataType, err
}

func migrateLegacyTextIDSchema(ctx context.Context, database *sql.DB) error {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	tables := []string{"jobs", "files", "api_keys", "workspaces", "organizations"}
	for _, table := range tables {
		legacy := table + "_legacy_text_ids"
		var exists bool
		if err := tx.QueryRowContext(ctx, legacyTableExistsQuery, legacy).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return fmt.Errorf("legacy table %s already exists; refusing to overwrite it", legacy)
		}
	}

	for _, table := range tables {
		legacy := table + "_legacy_text_ids"
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("alter table if exists %s rename to %s", quoteIdent(table), quoteIdent(legacy))); err != nil {
			return fmt.Errorf("rename %s to %s: %w", table, legacy, err)
		}
	}

	if _, err := tx.ExecContext(ctx, schemaSQL); err != nil {
		return fmt.Errorf("create bigint-id schema: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		insert into organizations (external_id, name, created_at)
		select id, name, created_at
		from organizations_legacy_text_ids
		on conflict (external_id) do nothing
	`); err != nil {
		return fmt.Errorf("copy organizations: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		insert into workspaces (external_id, organization_id, name, created_at)
		select w.id, o.id, w.name, w.created_at
		from workspaces_legacy_text_ids w
		join organizations o on o.external_id = w.organization_id
		on conflict (external_id) do nothing
	`); err != nil {
		return fmt.Errorf("copy workspaces: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		insert into api_keys (external_id, workspace_id, key_hash, status, created_at)
		select ak.id, w.id, ak.key_hash, ak.status, ak.created_at
		from api_keys_legacy_text_ids ak
		join workspaces w on w.external_id = ak.workspace_id
		on conflict (external_id) do nothing
	`); err != nil {
		return fmt.Errorf("copy api_keys: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		insert into files (
			external_id, workspace_id, filename, mime_type, size_bytes, sha256,
			s3_bucket, s3_key, downloadable, scope_type, scope_id, created_by_api_key_id, created_at, deleted_at
		)
		select f.id, w.id, f.filename, f.mime_type, f.size_bytes, f.sha256,
			f.s3_bucket, f.s3_key, f.downloadable, f.scope_type, f.scope_id, ak.id, f.created_at, f.deleted_at
		from files_legacy_text_ids f
		join workspaces w on w.external_id = f.workspace_id
		join api_keys ak on ak.external_id = f.created_by_api_key_id
		on conflict (external_id) do nothing
	`); err != nil {
		return fmt.Errorf("copy files: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		insert into jobs (
			external_id, workspace_id, type, status, payload, attempts,
			locked_by, locked_until, run_after, created_at, updated_at
		)
		select j.id, w.id, j.type, j.status, j.payload, j.attempts,
			j.locked_by, j.locked_until, j.run_after, j.created_at, j.updated_at
		from jobs_legacy_text_ids j
		join workspaces w on w.external_id = j.workspace_id
		on conflict (external_id) do nothing
	`); err != nil {
		return fmt.Errorf("copy jobs: %w", err)
	}

	return tx.Commit()
}

func (d *DB) Migrate(ctx context.Context) error {
	migrationPool, err := openPoolWithConfig(ctx, migrationPoolConfig(d.pool.Config()))
	if err != nil {
		return err
	}
	defer migrationPool.Close()
	standardDB := newStandardDB(migrationPool)
	defer standardDB.Close()

	dataType, err := idColumnDataType(ctx, standardDB, "organizations")
	if err != nil {
		return err
	}
	if dataType == "text" {
		if err := migrateLegacyTextIDSchema(ctx, standardDB); err != nil {
			return err
		}
	}
	if err := runGooseMigrations(ctx, standardDB); err != nil {
		return err
	}
	if err := dropForeignKeyConstraints(ctx, standardDB); err != nil {
		return err
	}
	for {
		count, err := d.BackfillUsageRecords(ctx, 500)
		if err != nil {
			return err
		}
		if count == 0 {
			return nil
		}
	}
}

func (d *DB) DropForeignKeyConstraints(ctx context.Context) error {
	standardDB := newStandardDB(d.pool)
	defer standardDB.Close()
	return dropForeignKeyConstraints(ctx, standardDB)
}

func dropForeignKeyConstraints(ctx context.Context, database *sql.DB) error {
	rows, err := database.QueryContext(ctx, `
		select cls.relname as table_name, con.conname as constraint_name
		from pg_constraint con
		join pg_class cls on cls.oid = con.conrelid
		join pg_namespace ns on ns.oid = cls.relnamespace
		where con.contype = 'f'
			and ns.oid = CAST(current_schema() AS regnamespace)
		order by cls.relname, con.conname
	`)
	if err != nil {
		return err
	}
	defer rows.Close()

	var constraints []foreignKeyRow
	for rows.Next() {
		var constraint foreignKeyRow
		if err := rows.Scan(&constraint.Table, &constraint.Name); err != nil {
			return err
		}
		constraints = append(constraints, constraint)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for _, fk := range constraints {
		if _, err := database.ExecContext(ctx, fmt.Sprintf("alter table %s drop constraint %s", quoteIdent(fk.Table), quoteIdent(fk.Name))); err != nil {
			return fmt.Errorf("drop foreign key %s on %s: %w", fk.Name, fk.Table, err)
		}
	}
	return nil
}

func (d *DB) Seed(ctx context.Context, bootstrap config.BootstrapConfig) error {
	return d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		organizationMapper := NewAdminOrganizationMapper(executor)
		workspaceMapper := NewAdminWorkspaceMapper(executor)
		userMapper := NewAdminUserMapper(executor)
		apiKeyMapper := NewAdminAPIKeyMapper(executor)

		if _, err := organizationMapper.LockSeed(ctx); err != nil {
			return err
		}
		organizationUUID, err := organizationMapper.SeedDefault(ctx, bootstrap.WorkspaceExternalID, bootstrap.OrganizationName)
		if err != nil {
			return err
		}
		workspaceUUID, err := workspaceMapper.SeedDefault(ctx, bootstrap.WorkspaceExternalID, organizationUUID, bootstrap.WorkspaceName)
		if err != nil {
			return err
		}
		userUUID, err := userMapper.SeedDefault(ctx, bootstrap.UserExternalID, organizationUUID, bootstrap.UserEmail, bootstrap.UserName)
		if err != nil {
			return err
		}

		for _, key := range bootstrap.SeedAPIKeys {
			if strings.TrimSpace(key.ExternalID) == "" || key.Key == "" {
				return errors.New("seed api keys must include external_id and key")
			}
			if err := apiKeyMapper.SeedDefault(ctx, seedAdminAPIKeyParams{
				ExternalID:        key.ExternalID,
				WorkspaceUUID:     workspaceUUID,
				KeyHash:           auth.HashAPIKey(key.Key),
				CreatedByUserUUID: userUUID,
				Name:              key.ExternalID,
				PartialKeyHint:    partialAPIKeyHint(key.Key),
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

func (d *DB) GetAPIKey(ctx context.Context, keyHash string) (APIKey, error) {
	mapper := NewAdminAPIKeyMapper(d.mapperDB)
	row, err := mapper.FindActiveByKeyHash(ctx, keyHash)
	if err != nil {
		return APIKey{}, mapNoRows(err)
	}
	return row.apiKey()
}

func (r apiKeyAuthRow) apiKey() (APIKey, error) {
	keyUUID, err := parseDBUUID("api_key_uuid", r.UUID)
	if err != nil {
		return APIKey{}, err
	}
	organizationUUID, err := parseDBUUID("organization_uuid", r.OrganizationUUID)
	if err != nil {
		return APIKey{}, err
	}
	workspaceUUID, err := parseDBUUID("workspace_uuid", r.WorkspaceUUID)
	if err != nil {
		return APIKey{}, err
	}
	return APIKey{
		UUID:                keyUUID,
		ExternalID:          r.ExternalID,
		OrganizationUUID:    organizationUUID,
		WorkspaceUUID:       workspaceUUID,
		WorkspaceExternalID: r.WorkspaceExternalID,
		WorkspaceArchivedAt: r.WorkspaceArchivedAt,
		RuntimeUserUUID:     r.RuntimeUserUUID,
	}, nil
}

func partialAPIKeyHint(key string) string {
	if len(key) <= 12 {
		return key
	}
	return key[:8] + "..." + key[len(key)-4:]
}

func quoteIdent(value string) string {
	return `"` + strings.ReplaceAll(value, `"`, `""`) + `"`
}

func quoteLiteral(value string) string {
	return `'` + strings.ReplaceAll(value, `'`, `''`) + `'`
}
