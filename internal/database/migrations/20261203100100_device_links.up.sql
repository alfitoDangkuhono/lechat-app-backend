-- One QR login attempt from the web (docs/WEB_QR_LINK_BACKEND_CONTRACT.md §2.2).
-- The bundle columns hold ciphertext the server cannot read; they are cleared
-- as soon as the link is consumed, rejected or expired.
CREATE TABLE IF NOT EXISTS device_links (
    id                          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    poll_token_hash             BYTEA NOT NULL CHECK (octet_length(poll_token_hash) = 32),
    status                      VARCHAR(16) NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending', 'scanned', 'approved', 'consumed', 'rejected', 'expired')),
    device_name                 VARCHAR(120) NOT NULL,
    platform                    VARCHAR(32)  NOT NULL DEFAULT 'web' CHECK (platform = 'web'),
    created_ip                  VARCHAR(45) NULL,
    user_agent                  TEXT NULL,
    user_id                     BIGINT NULL REFERENCES users(id) ON DELETE CASCADE,
    approver_session_id         UUID NULL REFERENCES user_sessions(id) ON DELETE SET NULL,
    phone_ephemeral_public_key  TEXT NULL,
    bundle_ciphertext           TEXT NULL,
    bundle_iv                   TEXT NULL,
    linked_session_id           UUID NULL REFERENCES user_sessions(id) ON DELETE SET NULL,
    expires_at                  TIMESTAMPTZ NOT NULL,
    scanned_at                  TIMESTAMPTZ NULL,
    approved_at                 TIMESTAMPTZ NULL,
    consumed_at                 TIMESTAMPTZ NULL,
    created_at                  TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    -- Only a pending link may be unclaimed.
    CONSTRAINT chk_device_links_scanned_user
        CHECK (status IN ('pending', 'expired') OR user_id IS NOT NULL),
    -- An approved link carries the whole bundle; any other state carries none.
    CONSTRAINT chk_device_links_bundle_state
        CHECK (
            (status = 'approved'
                AND bundle_ciphertext IS NOT NULL
                AND bundle_iv IS NOT NULL
                AND phone_ephemeral_public_key IS NOT NULL)
            OR
            (status <> 'approved'
                AND bundle_ciphertext IS NULL
                AND bundle_iv IS NULL
                AND phone_ephemeral_public_key IS NULL)
        )
);

CREATE INDEX IF NOT EXISTS idx_device_links_open_expires
    ON device_links (expires_at) WHERE status IN ('pending', 'scanned', 'approved');
CREATE INDEX IF NOT EXISTS idx_device_links_user_approved
    ON device_links (user_id) WHERE status = 'approved';
CREATE INDEX IF NOT EXISTS idx_device_links_closed_created
    ON device_links (created_at) WHERE status IN ('consumed', 'rejected', 'expired');
