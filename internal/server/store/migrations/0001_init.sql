-- Initial schema. Tokens: {{SERIAL}} = auto-increment primary key column type.
-- Times are stored as BIGINT unix milliseconds; booleans as INTEGER 0/1;
-- JSON as TEXT so both SQLite and PostgreSQL share one schema.

CREATE TABLE settings (
    k TEXT PRIMARY KEY,
    v TEXT NOT NULL
);

CREATE TABLE users (
    id                   TEXT PRIMARY KEY,
    username             TEXT NOT NULL UNIQUE,
    display_name         TEXT NOT NULL DEFAULT '',
    email                TEXT NOT NULL DEFAULT '',
    role                 TEXT NOT NULL,
    password_hash        TEXT NOT NULL DEFAULT '',
    must_change_password INTEGER NOT NULL DEFAULT 0,
    disabled             INTEGER NOT NULL DEFAULT 0,
    oidc_issuer          TEXT NOT NULL DEFAULT '',
    oidc_subject         TEXT NOT NULL DEFAULT '',
    failed_logins        INTEGER NOT NULL DEFAULT 0,
    locked_until         BIGINT NOT NULL DEFAULT 0,
    last_login           BIGINT NOT NULL DEFAULT 0,
    created              BIGINT NOT NULL,
    workspace            TEXT NOT NULL DEFAULT 'default'
);
CREATE INDEX users_oidc ON users (oidc_issuer, oidc_subject);

CREATE TABLE sessions (
    id_hash   TEXT PRIMARY KEY,
    user_id   TEXT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    csrf      TEXT NOT NULL,
    created   BIGINT NOT NULL,
    expires   BIGINT NOT NULL,
    last_seen BIGINT NOT NULL,
    ua_hash   TEXT NOT NULL DEFAULT '',
    ip_hash   TEXT NOT NULL DEFAULT '',
    via       TEXT NOT NULL DEFAULT 'local'
);
CREATE INDEX sessions_user ON sessions (user_id);
CREATE INDEX sessions_expires ON sessions (expires);

CREATE TABLE api_tokens (
    id        TEXT PRIMARY KEY,
    user_id   TEXT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    name      TEXT NOT NULL,
    prefix    TEXT NOT NULL,
    hash      TEXT NOT NULL UNIQUE,
    role      TEXT NOT NULL,
    created   BIGINT NOT NULL,
    expires   BIGINT NOT NULL DEFAULT 0,
    last_used BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX api_tokens_user ON api_tokens (user_id);

CREATE TABLE config_versions (
    id      {{SERIAL}},
    yaml    TEXT NOT NULL,
    author  TEXT NOT NULL DEFAULT '',
    created BIGINT NOT NULL,
    comment TEXT NOT NULL DEFAULT '',
    active  INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE jobs (
    id               TEXT PRIMARY KEY,
    type             TEXT NOT NULL,
    policy           TEXT NOT NULL DEFAULT '',
    request          TEXT NOT NULL DEFAULT '{}',
    status           TEXT NOT NULL,
    attempts         INTEGER NOT NULL DEFAULT 0,
    lease_owner      TEXT NOT NULL DEFAULT '',
    lease_expires    BIGINT NOT NULL DEFAULT 0,
    created          BIGINT NOT NULL,
    started          BIGINT NOT NULL DEFAULT 0,
    finished         BIGINT NOT NULL DEFAULT 0,
    result           TEXT NOT NULL DEFAULT '',
    error            TEXT NOT NULL DEFAULT '',
    created_by       TEXT NOT NULL DEFAULT '',
    trigger_name     TEXT NOT NULL DEFAULT '',
    schedule_key     TEXT NULL,
    scheduled_for    BIGINT NULL,
    cancel_requested INTEGER NOT NULL DEFAULT 0,
    UNIQUE (schedule_key, scheduled_for)
);
CREATE INDEX jobs_status ON jobs (status, created);
CREATE INDEX jobs_policy ON jobs (policy, type, created);
CREATE INDEX jobs_created ON jobs (created);

CREATE TABLE job_events (
    job_id  TEXT NOT NULL REFERENCES jobs (id) ON DELETE CASCADE,
    seq     BIGINT NOT NULL,
    time    BIGINT NOT NULL,
    level   TEXT NOT NULL,
    type    TEXT NOT NULL,
    message TEXT NOT NULL,
    unit_key TEXT NOT NULL DEFAULT '',
    destination TEXT NOT NULL DEFAULT '',
    fields  TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (job_id, seq)
);

CREATE TABLE snapshots_cache (
    destination TEXT NOT NULL,
    id          TEXT NOT NULL,
    unit_key    TEXT NOT NULL,
    time        BIGINT NOT NULL,
    size        BIGINT NOT NULL DEFAULT 0,
    info        TEXT NOT NULL,
    refreshed   BIGINT NOT NULL,
    PRIMARY KEY (destination, id)
);
CREATE INDEX snapshots_cache_unit ON snapshots_cache (destination, unit_key, time);

CREATE TABLE audit_log (
    seq       {{SERIAL}},
    time      BIGINT NOT NULL,
    actor     TEXT NOT NULL,
    action    TEXT NOT NULL,
    target    TEXT NOT NULL DEFAULT '',
    details   TEXT NOT NULL DEFAULT '',
    ip        TEXT NOT NULL DEFAULT '',
    prev_hash TEXT NOT NULL,
    hash      TEXT NOT NULL
);
CREATE INDEX audit_log_time ON audit_log (time);
