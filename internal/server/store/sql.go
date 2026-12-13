package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	// Database drivers (pure Go).
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// MaxEventsPerJob caps persisted events per job.
const MaxEventsPerJob = 20000

// GenesisHash is the prev_hash of the first audit entry.
const GenesisHash = "0000000000000000000000000000000000000000000000000000000000000000"

type sqlStore struct {
	db      *sql.DB
	driver  string
	auditMu sync.Mutex
}

// OpenSQLite opens (creating) a SQLite database at path. ":memory:" opens a
// private in-memory database (tests).
func OpenSQLite(ctx context.Context, path string) (Store, error) {
	var dsn string
	if path == ":memory:" {
		dsn = "file::memory:?_pragma=foreign_keys(1)&_pragma=busy_timeout(10000)&_txlock=immediate"
	} else {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, fmt.Errorf("creating database directory: %w", err)
		}
		dsn = "file:" + filepath.ToSlash(path) + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_txlock=immediate"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening sqlite: %w", err)
	}
	// A single connection serializes writers (SQLite is single-writer anyway)
	// and keeps in-memory databases consistent.
	db.SetMaxOpenConns(1)
	s := &sqlStore{db: db, driver: "sqlite"}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	if path != ":memory:" {
		_ = os.Chmod(path, 0o600)
	}
	return s, nil
}

// OpenPostgres opens a PostgreSQL database.
func OpenPostgres(ctx context.Context, dsn string) (Store, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening postgres: %w", err)
	}
	db.SetMaxOpenConns(20)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(30 * time.Minute)
	pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := db.PingContext(pctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("connecting to postgres: %w", err)
	}
	s := &sqlStore{db: db, driver: "postgres"}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *sqlStore) Driver() string { return s.driver }

func (s *sqlStore) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

func (s *sqlStore) Close() error { return s.db.Close() }

// q rebinds "?" placeholders for PostgreSQL.
func (s *sqlStore) q(query string) string {
	if s.driver != "postgres" {
		return query
	}
	var b strings.Builder
	n := 0
	for i := 0; i < len(query); i++ {
		if query[i] == '?' {
			n++
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(n))
			continue
		}
		b.WriteByte(query[i])
	}
	return b.String()
}

func (s *sqlStore) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return s.db.ExecContext(ctx, s.q(query), args...)
}

func ms(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func fromMS(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.UnixMilli(v).UTC()
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "unique constraint") || strings.Contains(m, "duplicate key") || strings.Contains(m, "sqlstate 23505")
}

// ---------------------------------------------------------------------------
// Migrations
// ---------------------------------------------------------------------------

type migration struct {
	version int
	name    string
	sql     string
}

func loadMigrations() ([]migration, error) {
	entries, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		return nil, err
	}
	var out []migration
	for _, e := range entries {
		name := e.Name()
		num, _, ok := strings.Cut(name, "_")
		if !ok {
			return nil, fmt.Errorf("migration %q: name must start with NNNN_", name)
		}
		v, err := strconv.Atoi(num)
		if err != nil {
			return nil, fmt.Errorf("migration %q: %w", name, err)
		}
		b, err := migrationsFS.ReadFile("migrations/" + name)
		if err != nil {
			return nil, err
		}
		out = append(out, migration{version: v, name: name, sql: string(b)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	return out, nil
}

func (s *sqlStore) dialect(sqlText string) string {
	serial := "INTEGER PRIMARY KEY AUTOINCREMENT"
	if s.driver == "postgres" {
		serial = "BIGSERIAL PRIMARY KEY"
	}
	return strings.ReplaceAll(sqlText, "{{SERIAL}}", serial)
}

func splitStatements(sqlText string) []string {
	var out []string
	var cur strings.Builder
	for _, line := range strings.Split(sqlText, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "--") || t == "" {
			continue
		}
		cur.WriteString(line)
		cur.WriteByte('\n')
		if strings.HasSuffix(t, ";") {
			out = append(out, strings.TrimSpace(cur.String()))
			cur.Reset()
		}
	}
	if strings.TrimSpace(cur.String()) != "" {
		out = append(out, strings.TrimSpace(cur.String()))
	}
	return out
}

func (s *sqlStore) migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied BIGINT NOT NULL)`); err != nil {
		return fmt.Errorf("creating schema_migrations: %w", err)
	}
	migs, err := loadMigrations()
	if err != nil {
		return err
	}
	for _, m := range migs {
		if err := s.applyMigration(ctx, m); err != nil {
			return fmt.Errorf("migration %s: %w", m.name, err)
		}
	}
	return nil
}

func (s *sqlStore) applyMigration(ctx context.Context, m migration) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op
	if s.driver == "postgres" {
		// Serialize concurrent migrators (multiple replicas starting at once).
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(727274001)`); err != nil {
			return err
		}
	}
	var n int
	if err := tx.QueryRowContext(ctx, s.q(`SELECT COUNT(*) FROM schema_migrations WHERE version = ?`), m.version).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	for _, stmt := range splitStatements(s.dialect(m.sql)) {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("%w\nstatement: %s", err, stmt)
		}
	}
	if _, err := tx.ExecContext(ctx, s.q(`INSERT INTO schema_migrations (version, name, applied) VALUES (?, ?, ?)`), m.version, m.name, time.Now().UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

// ---------------------------------------------------------------------------
// Settings
// ---------------------------------------------------------------------------

func (s *sqlStore) GetSetting(ctx context.Context, key string) (string, bool, error) {
	var v string
	err := s.db.QueryRowContext(ctx, s.q(`SELECT v FROM settings WHERE k = ?`), key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return v, true, nil
}

func (s *sqlStore) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.exec(ctx, `INSERT INTO settings (k, v) VALUES (?, ?) ON CONFLICT (k) DO UPDATE SET v = excluded.v`, key, value)
	return err
}

// ---------------------------------------------------------------------------
// Users
// ---------------------------------------------------------------------------

const userCols = `id, username, display_name, email, role, password_hash, must_change_password, disabled, oidc_issuer, oidc_subject, failed_logins, locked_until, last_login, created, workspace`

type scanner interface{ Scan(dest ...any) error }

func scanUser(r scanner) (*User, error) {
	var u User
	var must, dis int
	var locked, last, created int64
	if err := r.Scan(&u.ID, &u.Username, &u.DisplayName, &u.Email, &u.Role, &u.PasswordHash, &must, &dis, &u.OIDCIssuer, &u.OIDCSubject, &u.FailedLogins, &locked, &last, &created, &u.Workspace); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	u.MustChangePassword, u.Disabled = must != 0, dis != 0
	u.LockedUntil, u.LastLogin, u.Created = fromMS(locked), fromMS(last), fromMS(created)
	return &u, nil
}

func (s *sqlStore) CountUsers(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

func (s *sqlStore) CreateUser(ctx context.Context, u *User) error {
	if u.Created.IsZero() {
		u.Created = time.Now().UTC()
	}
	if u.Workspace == "" {
		u.Workspace = "default"
	}
	_, err := s.exec(ctx, `INSERT INTO users (`+userCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		u.ID, u.Username, u.DisplayName, u.Email, u.Role, u.PasswordHash, b2i(u.MustChangePassword), b2i(u.Disabled),
		u.OIDCIssuer, u.OIDCSubject, u.FailedLogins, ms(u.LockedUntil), ms(u.LastLogin), ms(u.Created), u.Workspace)
	if isUniqueViolation(err) {
		return ErrDuplicate
	}
	return err
}

func (s *sqlStore) UpdateUser(ctx context.Context, u *User) error {
	res, err := s.exec(ctx, `UPDATE users SET username = ?, display_name = ?, email = ?, role = ?, password_hash = ?, must_change_password = ?, disabled = ?, oidc_issuer = ?, oidc_subject = ?, failed_logins = ?, locked_until = ?, last_login = ?, workspace = ? WHERE id = ?`,
		u.Username, u.DisplayName, u.Email, u.Role, u.PasswordHash, b2i(u.MustChangePassword), b2i(u.Disabled), u.OIDCIssuer, u.OIDCSubject,
		u.FailedLogins, ms(u.LockedUntil), ms(u.LastLogin), u.Workspace, u.ID)
	if isUniqueViolation(err) {
		return ErrDuplicate
	}
	if err != nil {
		return err
	}
	return mustAffect(res)
}

func mustAffect(res sql.Result) error {
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *sqlStore) DeleteUser(ctx context.Context, id string) error {
	res, err := s.exec(ctx, `DELETE FROM users WHERE id = ?`, id)
	if err != nil {
		return err
	}
	return mustAffect(res)
}

func (s *sqlStore) GetUser(ctx context.Context, id string) (*User, error) {
	return scanUser(s.db.QueryRowContext(ctx, s.q(`SELECT `+userCols+` FROM users WHERE id = ?`), id))
}

func (s *sqlStore) GetUserByName(ctx context.Context, username string) (*User, error) {
	return scanUser(s.db.QueryRowContext(ctx, s.q(`SELECT `+userCols+` FROM users WHERE username = ?`), username))
}

func (s *sqlStore) GetUserBySubject(ctx context.Context, issuer, subject string) (*User, error) {
	return scanUser(s.db.QueryRowContext(ctx, s.q(`SELECT `+userCols+` FROM users WHERE oidc_issuer = ? AND oidc_subject = ?`), issuer, subject))
}

func (s *sqlStore) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+userCols+` FROM users ORDER BY username`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// Sessions
// ---------------------------------------------------------------------------

func (s *sqlStore) CreateSession(ctx context.Context, se *Session) error {
	_, err := s.exec(ctx, `INSERT INTO sessions (id_hash, user_id, csrf, created, expires, last_seen, ua_hash, ip_hash, via) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		se.IDHash, se.UserID, se.CSRF, ms(se.Created), ms(se.Expires), ms(se.LastSeen), se.UAHash, se.IPHash, se.Via)
	return err
}

func (s *sqlStore) GetSession(ctx context.Context, idHash string) (*Session, error) {
	var se Session
	var c, e, l int64
	err := s.db.QueryRowContext(ctx, s.q(`SELECT id_hash, user_id, csrf, created, expires, last_seen, ua_hash, ip_hash, via FROM sessions WHERE id_hash = ?`), idHash).
		Scan(&se.IDHash, &se.UserID, &se.CSRF, &c, &e, &l, &se.UAHash, &se.IPHash, &se.Via)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	se.Created, se.Expires, se.LastSeen = fromMS(c), fromMS(e), fromMS(l)
	return &se, nil
}

func (s *sqlStore) TouchSession(ctx context.Context, idHash string, lastSeen time.Time) error {
	_, err := s.exec(ctx, `UPDATE sessions SET last_seen = ? WHERE id_hash = ?`, ms(lastSeen), idHash)
	return err
}

func (s *sqlStore) DeleteSession(ctx context.Context, idHash string) error {
	_, err := s.exec(ctx, `DELETE FROM sessions WHERE id_hash = ?`, idHash)
	return err
}

func (s *sqlStore) DeleteUserSessions(ctx context.Context, userID string) error {
	_, err := s.exec(ctx, `DELETE FROM sessions WHERE user_id = ?`, userID)
	return err
}

func (s *sqlStore) DeleteUserSessionsExcept(ctx context.Context, userID, keep string) error {
	_, err := s.exec(ctx, `DELETE FROM sessions WHERE user_id = ? AND id_hash <> ?`, userID, keep)
	return err
}

func (s *sqlStore) DeleteExpiredSessions(ctx context.Context, now time.Time) (int64, error) {
	res, err := s.exec(ctx, `DELETE FROM sessions WHERE expires < ?`, ms(now))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ---------------------------------------------------------------------------
// API tokens
// ---------------------------------------------------------------------------

const tokenCols = `id, user_id, name, prefix, hash, role, created, expires, last_used` //nolint:gosec // G101: column names, not credentials

func scanToken(r scanner) (*APIToken, error) {
	var t APIToken
	var c, e, l int64
	if err := r.Scan(&t.ID, &t.UserID, &t.Name, &t.Prefix, &t.Hash, &t.Role, &c, &e, &l); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	t.Created, t.Expires, t.LastUsed = fromMS(c), fromMS(e), fromMS(l)
	return &t, nil
}

func (s *sqlStore) CreateToken(ctx context.Context, t *APIToken) error {
	if t.Created.IsZero() {
		t.Created = time.Now().UTC()
	}
	_, err := s.exec(ctx, `INSERT INTO api_tokens (`+tokenCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.UserID, t.Name, t.Prefix, t.Hash, t.Role, ms(t.Created), ms(t.Expires), ms(t.LastUsed))
	if isUniqueViolation(err) {
		return ErrDuplicate
	}
	return err
}

func (s *sqlStore) GetTokenByHash(ctx context.Context, hash string) (*APIToken, error) {
	return scanToken(s.db.QueryRowContext(ctx, s.q(`SELECT `+tokenCols+` FROM api_tokens WHERE hash = ?`), hash))
}

func (s *sqlStore) ListTokens(ctx context.Context, userID string) ([]APIToken, error) {
	query := `SELECT ` + tokenCols + ` FROM api_tokens`
	var args []any
	if userID != "" {
		query += ` WHERE user_id = ?`
		args = append(args, userID)
	}
	query += ` ORDER BY created DESC`
	rows, err := s.db.QueryContext(ctx, s.q(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []APIToken
	for rows.Next() {
		t, err := scanToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

func (s *sqlStore) DeleteToken(ctx context.Context, id string) error {
	res, err := s.exec(ctx, `DELETE FROM api_tokens WHERE id = ?`, id)
	if err != nil {
		return err
	}
	return mustAffect(res)
}

func (s *sqlStore) DeleteUserTokens(ctx context.Context, userID string) error {
	_, err := s.exec(ctx, `DELETE FROM api_tokens WHERE user_id = ?`, userID)
	return err
}

func (s *sqlStore) TouchToken(ctx context.Context, id string, t time.Time) error {
	_, err := s.exec(ctx, `UPDATE api_tokens SET last_used = ? WHERE id = ?`, ms(t), id)
	return err
}

// ---------------------------------------------------------------------------
// Config versions
// ---------------------------------------------------------------------------

func (s *sqlStore) SaveConfigVersion(ctx context.Context, v *ConfigVersion, activate bool) error {
	if v.Created.IsZero() {
		v.Created = time.Now().UTC()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if activate {
		if _, err := tx.ExecContext(ctx, `UPDATE config_versions SET active = 0 WHERE active = 1`); err != nil {
			return err
		}
	}
	err = tx.QueryRowContext(ctx, s.q(`INSERT INTO config_versions (yaml, author, created, comment, active) VALUES (?, ?, ?, ?, ?) RETURNING id`),
		v.YAML, v.Author, ms(v.Created), v.Comment, b2i(activate)).Scan(&v.ID)
	if err != nil {
		return err
	}
	v.Active = activate
	return tx.Commit()
}

func scanConfig(r scanner, withYAML bool) (*ConfigVersion, error) {
	var v ConfigVersion
	var c int64
	var a int
	var err error
	if withYAML {
		err = r.Scan(&v.ID, &v.YAML, &v.Author, &c, &v.Comment, &a)
	} else {
		err = r.Scan(&v.ID, &v.Author, &c, &v.Comment, &a)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	v.Created, v.Active = fromMS(c), a != 0
	return &v, nil
}

func (s *sqlStore) ActiveConfig(ctx context.Context) (*ConfigVersion, error) {
	return scanConfig(s.db.QueryRowContext(ctx, `SELECT id, yaml, author, created, comment, active FROM config_versions WHERE active = 1 ORDER BY id DESC LIMIT 1`), true)
}

func (s *sqlStore) GetConfigVersion(ctx context.Context, id int64) (*ConfigVersion, error) {
	return scanConfig(s.db.QueryRowContext(ctx, s.q(`SELECT id, yaml, author, created, comment, active FROM config_versions WHERE id = ?`), id), true)
}

func (s *sqlStore) ListConfigVersions(ctx context.Context, limit int) ([]ConfigVersion, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, s.q(`SELECT id, author, created, comment, active FROM config_versions ORDER BY id DESC LIMIT ?`), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ConfigVersion
	for rows.Next() {
		v, err := scanConfig(rows, false)
		if err != nil {
			return nil, err
		}
		out = append(out, *v)
	}
	return out, rows.Err()
}

func (s *sqlStore) ActivateConfig(ctx context.Context, id int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	var n int
	if err := tx.QueryRowContext(ctx, s.q(`SELECT COUNT(*) FROM config_versions WHERE id = ?`), id).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `UPDATE config_versions SET active = 0 WHERE active = 1`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.q(`UPDATE config_versions SET active = 1 WHERE id = ?`), id); err != nil {
		return err
	}
	return tx.Commit()
}

// ---------------------------------------------------------------------------
// Jobs
// ---------------------------------------------------------------------------

const jobCols = `id, type, policy, request, status, attempts, lease_owner, lease_expires, created, started, finished, result, error, created_by, trigger_name, schedule_key, scheduled_for, cancel_requested`

func scanJob(r scanner) (*Job, error) {
	var j Job
	var le, c, st, fi int64
	var sk sql.NullString
	var sf sql.NullInt64
	var cr int
	if err := r.Scan(&j.ID, &j.Type, &j.Policy, &j.Request, &j.Status, &j.Attempts, &j.LeaseOwner, &le, &c, &st, &fi, &j.Result, &j.Error, &j.CreatedBy, &j.Trigger, &sk, &sf, &cr); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	j.LeaseExpires, j.Created, j.Started, j.Finished = fromMS(le), fromMS(c), fromMS(st), fromMS(fi)
	j.ScheduleKey = sk.String
	if sf.Valid {
		j.ScheduledFor = fromMS(sf.Int64)
	}
	j.CancelRequested = cr != 0
	return &j, nil
}

func (s *sqlStore) EnqueueJob(ctx context.Context, j *Job) error {
	if j.Created.IsZero() {
		j.Created = time.Now().UTC()
	}
	if j.Status == "" {
		j.Status = JobQueued
	}
	if j.Request == "" {
		j.Request = "{}"
	}
	var sk any
	var sf any
	if j.ScheduleKey != "" {
		sk, sf = j.ScheduleKey, ms(j.ScheduledFor)
	}
	_, err := s.exec(ctx, `INSERT INTO jobs (id, type, policy, request, status, attempts, created, created_by, trigger_name, schedule_key, scheduled_for) VALUES (?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?)`,
		j.ID, j.Type, j.Policy, j.Request, j.Status, ms(j.Created), j.CreatedBy, j.Trigger, sk, sf)
	if isUniqueViolation(err) {
		return ErrDuplicate
	}
	return err
}

func (s *sqlStore) GetJob(ctx context.Context, id string) (*Job, error) {
	return scanJob(s.db.QueryRowContext(ctx, s.q(`SELECT `+jobCols+` FROM jobs WHERE id = ?`), id))
}

func (s *sqlStore) ListJobs(ctx context.Context, f JobFilter) ([]Job, error) {
	var where []string
	var args []any
	if f.Type != "" {
		where = append(where, "type = ?")
		args = append(args, f.Type)
	}
	if f.Policy != "" {
		where = append(where, "policy = ?")
		args = append(args, f.Policy)
	}
	if f.Status != "" {
		where = append(where, "status = ?")
		args = append(args, f.Status)
	}
	if !f.Before.IsZero() {
		if f.BeforeID != "" {
			where = append(where, "(created < ? OR (created = ? AND id < ?))")
			args = append(args, ms(f.Before), ms(f.Before), f.BeforeID)
		} else {
			where = append(where, "created < ?")
			args = append(args, ms(f.Before))
		}
	}
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	query := `SELECT ` + jobCols + ` FROM jobs`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY created DESC, id DESC LIMIT ?"
	args = append(args, limit)
	return s.queryJobs(ctx, query, args...)
}

func (s *sqlStore) queryJobs(ctx context.Context, query string, args ...any) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, s.q(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *j)
	}
	return out, rows.Err()
}

func (s *sqlStore) LeaseJob(ctx context.Context, owner string, lease time.Duration, now time.Time) (*Job, error) {
	lock := ""
	if s.driver == "postgres" {
		lock = " FOR UPDATE SKIP LOCKED"
	}
	query := `UPDATE jobs SET status = 'running', lease_owner = ?, lease_expires = ?, attempts = attempts + 1,
		started = CASE WHEN started = 0 THEN ? ELSE started END
		WHERE id = (
			SELECT j.id FROM jobs j
			WHERE j.status = 'queued'
			  AND NOT (j.type = 'backup' AND j.policy <> '' AND EXISTS (
			      SELECT 1 FROM jobs r WHERE r.status = 'running' AND r.type = 'backup' AND r.policy = j.policy))
			ORDER BY j.created, j.id
			LIMIT 1` + lock + `
		) AND status = 'queued'
		RETURNING ` + jobCols
	j, err := scanJob(s.db.QueryRowContext(ctx, s.q(query), owner, ms(now.Add(lease)), ms(now)))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return j, err
}

func (s *sqlStore) RenewLease(ctx context.Context, id, owner string, until time.Time) (bool, error) {
	res, err := s.exec(ctx, `UPDATE jobs SET lease_expires = ? WHERE id = ? AND lease_owner = ? AND status = 'running'`, ms(until), id, owner)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, ErrConflict
	}
	var cr int
	if err := s.db.QueryRowContext(ctx, s.q(`SELECT cancel_requested FROM jobs WHERE id = ?`), id).Scan(&cr); err != nil {
		return false, err
	}
	return cr != 0, nil
}

func (s *sqlStore) FinishJob(ctx context.Context, id, owner, status, result, errMsg string, now time.Time) error {
	query := `UPDATE jobs SET status = ?, result = ?, error = ?, finished = ?, lease_owner = '', lease_expires = 0 WHERE id = ? AND status = 'running'`
	args := []any{status, result, errMsg, ms(now), id}
	if owner != "" {
		query += ` AND lease_owner = ?`
		args = append(args, owner)
	}
	res, err := s.exec(ctx, query, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrConflict
	}
	return nil
}

func (s *sqlStore) RequestCancel(ctx context.Context, id string, now time.Time) (*Job, error) {
	if _, err := s.exec(ctx, `UPDATE jobs SET status = 'cancelled', finished = ?, error = 'cancelled before start' WHERE id = ? AND status = 'queued'`, ms(now), id); err != nil {
		return nil, err
	}
	if _, err := s.exec(ctx, `UPDATE jobs SET cancel_requested = 1 WHERE id = ? AND status = 'running'`, id); err != nil {
		return nil, err
	}
	return s.GetJob(ctx, id)
}

func (s *sqlStore) RequeueExpired(ctx context.Context, now time.Time, maxAttempts int) (int64, int64, error) {
	res, err := s.exec(ctx, `UPDATE jobs SET status = 'failed', finished = ?, error = 'lease expired too many times (worker lost)', lease_owner = '', lease_expires = 0
		WHERE status = 'running' AND lease_expires > 0 AND lease_expires < ? AND attempts >= ?`, ms(now), ms(now), maxAttempts)
	if err != nil {
		return 0, 0, err
	}
	failed, _ := res.RowsAffected()
	res, err = s.exec(ctx, `UPDATE jobs SET status = 'queued', lease_owner = '', lease_expires = 0
		WHERE status = 'running' AND lease_expires > 0 AND lease_expires < ? AND attempts < ?`, ms(now), maxAttempts)
	if err != nil {
		return 0, failed, err
	}
	requeued, _ := res.RowsAffected()
	return requeued, failed, nil
}

func (s *sqlStore) LatestJobs(ctx context.Context, jobType string) ([]Job, error) {
	return s.queryJobs(ctx, `SELECT `+jobCols+` FROM jobs j WHERE type = ? AND created = (
		SELECT MAX(created) FROM jobs k WHERE k.type = j.type AND k.policy = j.policy) ORDER BY policy`, jobType)
}

// ---------------------------------------------------------------------------
// Job events
// ---------------------------------------------------------------------------

func (s *sqlStore) AppendJobEvents(ctx context.Context, evs []JobEvent) error {
	if len(evs) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	stmt, err := tx.PrepareContext(ctx, s.q(`INSERT INTO job_events (job_id, seq, time, level, type, message, unit_key, destination, fields) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`))
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, e := range evs {
		if e.Seq > MaxEventsPerJob {
			continue
		}
		if _, err := stmt.ExecContext(ctx, e.JobID, e.Seq, ms(e.Time), e.Level, e.Type, e.Message, e.UnitKey, e.Destination, e.Fields); err != nil {
			// Events for jobs deleted meanwhile are dropped.
			if strings.Contains(strings.ToLower(err.Error()), "foreign key") {
				continue
			}
			return err
		}
	}
	return tx.Commit()
}

func (s *sqlStore) ListJobEvents(ctx context.Context, jobID string, afterSeq int64, limit int) ([]JobEvent, error) {
	if limit <= 0 || limit > 5000 {
		limit = 1000
	}
	rows, err := s.db.QueryContext(ctx, s.q(`SELECT job_id, seq, time, level, type, message, unit_key, destination, fields FROM job_events WHERE job_id = ? AND seq > ? ORDER BY seq LIMIT ?`), jobID, afterSeq, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []JobEvent
	for rows.Next() {
		var e JobEvent
		var t int64
		if err := rows.Scan(&e.JobID, &e.Seq, &t, &e.Level, &e.Type, &e.Message, &e.UnitKey, &e.Destination, &e.Fields); err != nil {
			return nil, err
		}
		e.Time = fromMS(t)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *sqlStore) LastJobEventSeq(ctx context.Context, jobID string) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, s.q(`SELECT COALESCE(MAX(seq), 0) FROM job_events WHERE job_id = ?`), jobID).Scan(&n)
	return n, err
}

// ---------------------------------------------------------------------------
// Snapshot cache
// ---------------------------------------------------------------------------

func (s *sqlStore) ReplaceSnapshots(ctx context.Context, destination string, rows []SnapshotRow) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.ExecContext(ctx, s.q(`DELETE FROM snapshots_cache WHERE destination = ?`), destination); err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, s.q(`INSERT INTO snapshots_cache (destination, id, unit_key, time, size, info, refreshed) VALUES (?, ?, ?, ?, ?, ?, ?)`))
	if err != nil {
		return err
	}
	defer stmt.Close()
	now := time.Now().UTC()
	for _, r := range rows {
		if _, err := stmt.ExecContext(ctx, destination, r.ID, r.UnitKey, ms(r.Time), r.Size, r.Info, ms(now)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *sqlStore) UpsertSnapshot(ctx context.Context, r SnapshotRow) error {
	_, err := s.exec(ctx, `INSERT INTO snapshots_cache (destination, id, unit_key, time, size, info, refreshed) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (destination, id) DO UPDATE SET unit_key = excluded.unit_key, time = excluded.time, size = excluded.size, info = excluded.info, refreshed = excluded.refreshed`,
		r.Destination, r.ID, r.UnitKey, ms(r.Time), r.Size, r.Info, ms(time.Now()))
	return err
}

func (s *sqlStore) DeleteSnapshot(ctx context.Context, destination, id string) error {
	_, err := s.exec(ctx, `DELETE FROM snapshots_cache WHERE destination = ? AND id = ?`, destination, id)
	return err
}

func scanSnapshot(r scanner) (*SnapshotRow, error) {
	var row SnapshotRow
	var t, ref int64
	if err := r.Scan(&row.Destination, &row.ID, &row.UnitKey, &t, &row.Size, &row.Info, &ref); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	row.Time, row.Refreshed = fromMS(t), fromMS(ref)
	return &row, nil
}

func (s *sqlStore) ListSnapshots(ctx context.Context, destination, unitKey string, limit int) ([]SnapshotRow, error) {
	if limit <= 0 || limit > 10000 {
		limit = 1000
	}
	query := `SELECT destination, id, unit_key, time, size, info, refreshed FROM snapshots_cache WHERE destination = ?`
	args := []any{destination}
	if unitKey != "" {
		query += ` AND unit_key = ?`
		args = append(args, unitKey)
	}
	query += ` ORDER BY time DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, s.q(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SnapshotRow
	for rows.Next() {
		r, err := scanSnapshot(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

func (s *sqlStore) GetSnapshot(ctx context.Context, destination, id string) (*SnapshotRow, error) {
	return scanSnapshot(s.db.QueryRowContext(ctx, s.q(`SELECT destination, id, unit_key, time, size, info, refreshed FROM snapshots_cache WHERE destination = ? AND id = ?`), destination, id))
}

func (s *sqlStore) SnapshotUnits(ctx context.Context, destination string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, s.q(`SELECT DISTINCT unit_key FROM snapshots_cache WHERE destination = ? ORDER BY unit_key`), destination)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func (s *sqlStore) SnapshotSummary(ctx context.Context) ([]DestinationSummary, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT destination, COUNT(*), COUNT(DISTINCT unit_key), COALESCE(SUM(size), 0), COALESCE(MAX(time), 0), COALESCE(MAX(refreshed), 0) FROM snapshots_cache GROUP BY destination ORDER BY destination`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DestinationSummary
	for rows.Next() {
		var d DestinationSummary
		var latest, ref int64
		if err := rows.Scan(&d.Destination, &d.Snapshots, &d.Units, &d.Bytes, &latest, &ref); err != nil {
			return nil, err
		}
		d.Latest, d.Refreshed = fromMS(latest), fromMS(ref)
		out = append(out, d)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// Audit log
// ---------------------------------------------------------------------------

// canonicalAudit is the hashed representation of an entry. Field order is
// fixed by the struct definition, so the encoding is deterministic.
type canonicalAudit struct {
	Time    int64  `json:"time"`
	Actor   string `json:"actor"`
	Action  string `json:"action"`
	Target  string `json:"target"`
	Details string `json:"details"`
	IP      string `json:"ip"`
}

// AuditHash computes the chained hash of an entry.
func AuditHash(prev string, e AuditEntry) string {
	b, _ := json.Marshal(canonicalAudit{Time: ms(e.Time), Actor: e.Actor, Action: e.Action, Target: e.Target, Details: e.Details, IP: e.IP})
	h := sha256.New()
	h.Write([]byte(prev))
	h.Write([]byte{'\n'})
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

func (s *sqlStore) AppendAudit(ctx context.Context, e *AuditEntry) error {
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	}
	// Millisecond precision is what is stored and hashed.
	e.Time = fromMS(ms(e.Time))
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if s.driver == "postgres" {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(727274002)`); err != nil {
			return err
		}
	}
	prev := GenesisHash
	err = tx.QueryRowContext(ctx, `SELECT hash FROM audit_log ORDER BY seq DESC LIMIT 1`).Scan(&prev)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	e.PrevHash = prev
	e.Hash = AuditHash(prev, *e)
	if err := tx.QueryRowContext(ctx, s.q(`INSERT INTO audit_log (time, actor, action, target, details, ip, prev_hash, hash) VALUES (?, ?, ?, ?, ?, ?, ?, ?) RETURNING seq`),
		ms(e.Time), e.Actor, e.Action, e.Target, e.Details, e.IP, e.PrevHash, e.Hash).Scan(&e.Seq); err != nil {
		return err
	}
	return tx.Commit()
}

func scanAudit(r scanner) (*AuditEntry, error) {
	var e AuditEntry
	var t int64
	if err := r.Scan(&e.Seq, &t, &e.Actor, &e.Action, &e.Target, &e.Details, &e.IP, &e.PrevHash, &e.Hash); err != nil {
		return nil, err
	}
	e.Time = fromMS(t)
	return &e, nil
}

func (s *sqlStore) ListAudit(ctx context.Context, beforeSeq int64, limit int) ([]AuditEntry, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	query := `SELECT seq, time, actor, action, target, details, ip, prev_hash, hash FROM audit_log`
	var args []any
	if beforeSeq > 0 {
		query += ` WHERE seq < ?`
		args = append(args, beforeSeq)
	}
	query += ` ORDER BY seq DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, s.q(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		e, err := scanAudit(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *e)
	}
	return out, rows.Err()
}

func (s *sqlStore) IterateAudit(ctx context.Context, fn func(AuditEntry) error) error {
	var last int64
	for {
		batch, err := s.auditBatch(ctx, last, 1000)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		// The batch is fully read before fn runs so no connection is held
		// while callers do slow work (e.g. streaming an export).
		for _, e := range batch {
			if err := fn(e); err != nil {
				return err
			}
			last = e.Seq
		}
	}
}

func (s *sqlStore) auditBatch(ctx context.Context, after int64, limit int) ([]AuditEntry, error) {
	rows, err := s.db.QueryContext(ctx, s.q(`SELECT seq, time, actor, action, target, details, ip, prev_hash, hash FROM audit_log WHERE seq > ? ORDER BY seq LIMIT ?`), after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var batch []AuditEntry
	for rows.Next() {
		e, err := scanAudit(rows)
		if err != nil {
			return nil, err
		}
		batch = append(batch, *e)
	}
	return batch, rows.Err()
}

// VerifyAudit recomputes the hash chain. It returns the number of entries
// checked and the first broken sequence number (0 when intact).
func VerifyAudit(ctx context.Context, st Store) (checked int64, brokenAt int64, reason string, err error) {
	prev := GenesisHash
	err = st.IterateAudit(ctx, func(e AuditEntry) error {
		checked++
		if e.PrevHash != prev {
			brokenAt, reason = e.Seq, "prev_hash does not match previous entry's hash (entry removed or reordered)"
			return errStop
		}
		if AuditHash(e.PrevHash, e) != e.Hash {
			brokenAt, reason = e.Seq, "hash mismatch (entry modified)"
			return errStop
		}
		prev = e.Hash
		return nil
	})
	if errors.Is(err, errStop) {
		err = nil
	}
	return checked, brokenAt, reason, err
}

var errStop = errors.New("stop")

// Open opens the store for a driver.
func Open(ctx context.Context, driver, sqlitePath, dsn string) (Store, error) {
	switch driver {
	case "", "sqlite":
		return OpenSQLite(ctx, sqlitePath)
	case "postgres":
		return OpenPostgres(ctx, dsn)
	default:
		return nil, fmt.Errorf("unknown store driver %q", driver)
	}
}
