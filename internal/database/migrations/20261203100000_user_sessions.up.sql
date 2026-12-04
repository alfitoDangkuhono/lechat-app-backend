-- One row per login on one device (docs/WEB_QR_LINK_BACKEND_CONTRACT.md §2.1).
-- The row id is the JWT "sid" claim; revoking the row ends every token of
-- that session, refresh tokens included.
CREATE TABLE IF NOT EXISTS user_sessions (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id         BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    kind            VARCHAR(16)  NOT NULL CHECK (kind IN ('primary', 'linked')),
    device_name     VARCHAR(120) NOT NULL,
    platform        VARCHAR(32)  NOT NULL CHECK (platform IN ('android', 'ios', 'web', 'unknown')),
    created_ip      VARCHAR(45) NULL,
    user_agent      TEXT NULL,
    last_seen_at    TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    revoked_at      TIMESTAMPTZ NULL,
    revoked_reason  VARCHAR(32) NULL
        CHECK (revoked_reason IS NULL OR revoked_reason IN
               ('logout', 'removed_by_primary', 'identity_changed', 'expired')),
    CONSTRAINT chk_user_sessions_revoked_pair
        CHECK ((revoked_at IS NULL) = (revoked_reason IS NULL))
);

CREATE INDEX IF NOT EXISTS idx_user_sessions_user_active
    ON user_sessions (user_id, kind) WHERE revoked_at IS NULL;
