-- Add opt-in per-upstream flag allowing personal/single-owner accounts to pass through
-- upstream 302 redirect URLs that contain an AccessToken/api_key query parameter.
-- Default is strictly 0 (disabled) and enforced off for authorized_shared accounts in code.
ALTER TABLE upstreams ADD COLUMN allow_token_redirect INTEGER NOT NULL DEFAULT 0;
