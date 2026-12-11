-- Replace routing-log usage with request and provider-attempt accounting.
DROP TABLE usage_events;
DROP TABLE usage_monthly;

-- One row per request. Metadata only: never prompts or responses.
-- user_name and token_name are snapshots, so rows stay attributable after deletions.
-- Token counts are NULL when unknown, never zero.
CREATE TABLE usage_requests (
    id                    INTEGER PRIMARY KEY,
    request_id            TEXT    NOT NULL UNIQUE,
    created_at            INTEGER NOT NULL,
    user_id               INTEGER,
    user_name             TEXT    NOT NULL DEFAULT '',
    token_id              INTEGER,
    token_name            TEXT    NOT NULL DEFAULT '',
    route                 TEXT    NOT NULL DEFAULT '',
    model                 TEXT,
    target                TEXT,
    tier                  TEXT,
    prompt_tokens         INTEGER,
    cached_tokens         INTEGER,
    cache_creation_tokens INTEGER,
    completion_tokens     INTEGER,
    reasoning_tokens      INTEGER,
    -- Tokens spent by classifier or judge calls while routing this request.
    routing_tokens        INTEGER,
    latency_ms            INTEGER,
    status                INTEGER,
    error                 TEXT    NOT NULL DEFAULT '',
    -- Sum of the priced parts of this request. cost_unknown is set when a model it used
    -- has no price, and then the cost is shown as unknown, never as a partial amount.
    cost                  REAL,
    cost_unknown          INTEGER NOT NULL DEFAULT 0,
    currency              TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX usage_requests_created ON usage_requests(created_at);
CREATE INDEX usage_requests_user_created ON usage_requests(user_name, created_at);
CREATE INDEX usage_requests_token ON usage_requests(token_id);

CREATE TABLE usage_attempts (
    request_id            TEXT NOT NULL REFERENCES usage_requests(request_id) ON DELETE CASCADE,
    seq                   INTEGER NOT NULL,
    target                TEXT NOT NULL,
    model                 TEXT NOT NULL,
    purpose               TEXT NOT NULL,
    provider_status       INTEGER,
    outcome               TEXT NOT NULL,
    disposition           TEXT NOT NULL,
    served                INTEGER NOT NULL,
    prompt_tokens         INTEGER,
    cached_tokens         INTEGER,
    cache_creation_tokens INTEGER,
    completion_tokens     INTEGER,
    reasoning_tokens      INTEGER,
    usage_state           TEXT NOT NULL,
    cost                  REAL,
    cost_state            TEXT NOT NULL,
    currency              TEXT NOT NULL,
    PRIMARY KEY (request_id, seq)
);
CREATE UNIQUE INDEX usage_one_served ON usage_attempts(request_id) WHERE served = 1;
CREATE INDEX usage_attempts_target ON usage_attempts(target);

CREATE TABLE usage_request_costs (
    request_id TEXT NOT NULL REFERENCES usage_requests(request_id) ON DELETE CASCADE,
    currency   TEXT NOT NULL,
    cost       REAL NOT NULL,
    PRIMARY KEY (request_id, currency)
);

CREATE TABLE usage_monthly_costs (
    month      TEXT NOT NULL,
    dimension  TEXT NOT NULL,
    label      TEXT NOT NULL,
    currency   TEXT NOT NULL,
    cost       REAL,
    incomplete INTEGER NOT NULL,
    PRIMARY KEY (month, dimension, label, currency)
);

CREATE TABLE usage_monthly_targets (
    month             TEXT NOT NULL,
    target            TEXT NOT NULL,
    attempts          INTEGER NOT NULL,
    served            INTEGER NOT NULL,
    prompt_tokens     INTEGER,
    completion_tokens INTEGER,
    PRIMARY KEY (month, target)
);

-- Monthly per-user totals, kept after per-request rows expire.
CREATE TABLE usage_monthly (
    month             TEXT    NOT NULL,
    user_name         TEXT    NOT NULL,
    requests          INTEGER NOT NULL DEFAULT 0,
    errors            INTEGER NOT NULL DEFAULT 0,
    prompt_tokens     INTEGER NOT NULL DEFAULT 0,
    cached_tokens     INTEGER NOT NULL DEFAULT 0,
    completion_tokens INTEGER NOT NULL DEFAULT 0,
    cost              REAL,
    PRIMARY KEY (month, user_name)
);
