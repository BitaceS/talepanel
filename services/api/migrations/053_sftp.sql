-- SFTP access per server. The node runs the SSH/SFTP server; every login is
-- checked by the panel: the user signs in with one of their SSH public keys
-- or their SFTP password, and needs server.files on the server they chose.

-- Public keys a user may sign in with ("authorized_keys" of the account).
CREATE TABLE IF NOT EXISTS user_ssh_keys (
    id           UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id      UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name         TEXT        NOT NULL,
    -- "<type> <base64>", without the comment the user pasted.
    public_key   TEXT        NOT NULL,
    -- OpenSSH style "SHA256:..." fingerprint, what clients show.
    fingerprint  TEXT        NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_used_at TIMESTAMPTZ,
    CONSTRAINT user_ssh_keys_name_length CHECK (char_length(name) BETWEEN 1 AND 64),
    CONSTRAINT user_ssh_keys_unique_per_user UNIQUE (user_id, fingerprint)
);

CREATE INDEX IF NOT EXISTS idx_user_ssh_keys_fingerprint ON user_ssh_keys (fingerprint);

-- A generated password for SFTP only (never the account password, which
-- could bypass 2FA). bcrypt hash; NULL = no SFTP password.
ALTER TABLE users ADD COLUMN IF NOT EXISTS sftp_password_hash TEXT;
ALTER TABLE users ADD COLUMN IF NOT EXISTS sftp_password_set_at TIMESTAMPTZ;
