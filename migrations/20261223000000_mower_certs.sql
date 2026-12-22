-- +goose Up
-- Certificates that a mower gets with a one-time code (wiki Mower-Protocol §18,
-- wiki Server-App "Certificates by one-time code"). No private key and no
-- device code is in the database.

-- Every login certificate that the app signed.
CREATE TABLE mower_certs (
    id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    -- Lower-case hex.
    serial       text NOT NULL UNIQUE CHECK (serial ~ '^[0-9a-f]+$'),
    name         text NOT NULL CHECK (name ~ '^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$'),
    -- The login certificate, then the signing certificate.
    pem          text NOT NULL,
    not_before   timestamptz NOT NULL,
    not_after    timestamptz NOT NULL,
    -- The login name, as text: the record stays when the user is deleted.
    approved_by  text NOT NULL,
    approved_at  timestamptz NOT NULL,
    -- When the mower got it, and the end of the link certificate it got with it.
    collected_at timestamptz,
    link_until   timestamptz,
    -- The first live "online" after that, and the first login that is
    -- known to use this certificate.
    online_at    timestamptz,
    used_at      timestamptz,
    revoked_at   timestamptz
);
CREATE INDEX mower_certs_name ON mower_certs (name, id DESC);

-- The one-time codes: one per key of a mower, so a new request ends the older code.
CREATE TABLE mower_codes (
    -- SubjectPublicKeyInfo, DER.
    public_key    bytea PRIMARY KEY,
    -- SHA-256 of the device code.
    device_hash   bytea NOT NULL UNIQUE,
    -- 8 letters, without the "-".
    user_code     text NOT NULL UNIQUE,
    -- Until when a person can approve it, then until when the mower can collect.
    ends_at       timestamptz NOT NULL,
    -- The certificate of the approval; null before.
    cert          bigint REFERENCES mower_certs (id)
);
