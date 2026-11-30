-- Migration 0008: OpenID Connect (Identity / auth.ggto.de) explicit binding & Back-Channel Logout support
-- Non-destructive migration: preserves all existing users, tokens, upstreams, and watch history.

CREATE TABLE IF NOT EXISTS user_oidc_identities (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL UNIQUE REFERENCES users(id) ON DELETE CASCADE,
    issuer TEXT NOT NULL,
    subject TEXT NOT NULL,
    issuer_subject_hash TEXT NOT NULL UNIQUE,
    display_name TEXT NOT NULL DEFAULT '',
    preferred_username TEXT NOT NULL DEFAULT '',
    display_email TEXT NOT NULL DEFAULT '',
    last_used_at DATETIME,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_user_oidc_identities_issuer ON user_oidc_identities(issuer);

CREATE TABLE IF NOT EXISTS oidc_auth_transactions (
    state_hash TEXT PRIMARY KEY,
    purpose TEXT NOT NULL CHECK (purpose IN ('login', 'bind_init', 'bind')),
    browser_binding_hash TEXT NOT NULL DEFAULT '',
    client_challenge TEXT NOT NULL DEFAULT '',
    nonce_hash TEXT NOT NULL DEFAULT '',
    pkce_verifier_enc TEXT NOT NULL DEFAULT '',
    user_id TEXT NOT NULL DEFAULT '',
    redirect_uri TEXT NOT NULL DEFAULT '',
    return_to TEXT NOT NULL DEFAULT '',
    expires_at DATETIME NOT NULL,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_oidc_auth_tx_expires ON oidc_auth_transactions(expires_at);

CREATE TABLE IF NOT EXISTS oidc_exchange_codes (
    code_hash TEXT PRIMARY KEY,
    purpose TEXT NOT NULL CHECK (purpose IN ('login', 'bind')),
    browser_binding_hash TEXT NOT NULL DEFAULT '',
    client_challenge TEXT NOT NULL DEFAULT '',
    user_id TEXT NOT NULL,
    issuer TEXT NOT NULL,
    subject TEXT NOT NULL,
    display_name TEXT NOT NULL DEFAULT '',
    preferred_username TEXT NOT NULL DEFAULT '',
    display_email TEXT NOT NULL DEFAULT '',
    oidc_session_key TEXT NOT NULL DEFAULT '',
    return_to TEXT NOT NULL DEFAULT '',
    expires_at DATETIME NOT NULL,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_oidc_exchange_codes_expires ON oidc_exchange_codes(expires_at);

ALTER TABLE user_tokens ADD COLUMN oidc_session_key TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_user_tokens_oidc_session ON user_tokens(oidc_session_key) WHERE oidc_session_key != '';
