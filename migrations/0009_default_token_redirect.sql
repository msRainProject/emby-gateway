-- Tokenized 302 (AccessToken / api_key) and authorized direct redirect are always on.
-- Existing opt-in flags are forced true; the admin UI no longer exposes these switches.
UPDATE upstreams SET allow_direct_redirect = 1, allow_token_redirect = 1;
