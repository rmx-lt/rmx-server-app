-- +goose Up
-- Signed firmware images of the autopilot (wiki Mower-Protocol §6, wiki
-- Server-App "Firmware versions"), and the tokens of the scripts that may
-- upload one.

CREATE TABLE firmware_images (
    -- From the image itself; the mower asks for the file "<version>.bin".
    version     text PRIMARY KEY CHECK (version ~ '^[A-Za-z0-9._-]{1,31}$'),
    size        integer NOT NULL,
    sha256      bytea NOT NULL CHECK (length(sha256) = 32),
    image       bytea NOT NULL,
    notes       text NOT NULL,
    uploaded_at timestamptz NOT NULL DEFAULT now(),
    uploaded_by text NOT NULL
);
-- Not compressed: a chunk is then read without the rest of the image.
ALTER TABLE firmware_images ALTER COLUMN image SET STORAGE EXTERNAL;

CREATE TABLE upload_tokens (
    name         text PRIMARY KEY,
    -- SHA-256 of the token; the token itself is not stored.
    token_hash   bytea NOT NULL UNIQUE,
    created_at   timestamptz NOT NULL DEFAULT now(),
    last_used_at timestamptz
);
