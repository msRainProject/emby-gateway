-- Per-device encrypted upstream Emby access tokens so each downstream device
-- maintains its own upstream Emby session bound to its deterministic DeviceId.
ALTER TABLE device_authorizations ADD COLUMN encrypted_access_token TEXT NOT NULL DEFAULT '';
