-- +goose Up
-- Logs and crash reports of the mowers (wiki Mower-Protocol §19, wiki
-- Server-App "Logs and crash reports"). Passwords and keys that the server can
-- recognize are removed before a row is written.

CREATE TABLE mower_logs (
    device      text NOT NULL REFERENCES devices (name) ON DELETE CASCADE,
    boot        bigint NOT NULL,
    -- The number of the line since the start of the mower, from 0.
    line        bigint NOT NULL,
    -- Seconds since that start.
    uptime      double precision NOT NULL,
    time        timestamptz NOT NULL,
    -- The mower had no clock: the server worked the time out.
    estimated   boolean NOT NULL,
    level       text NOT NULL CHECK (level IN ('error', 'warning', 'info', 'debug')),
    part        text NOT NULL,
    text        text NOT NULL,
    received_at timestamptz NOT NULL,
    PRIMARY KEY (device, boot, line)
);
CREATE INDEX mower_logs_time ON mower_logs (device, time DESC);

-- A row exists since the first crash/info; data is null until the server has the whole report.
CREATE TABLE crash_reports (
    device          text NOT NULL REFERENCES devices (name) ON DELETE CASCADE,
    -- Of the report as the mower has it, lower-case hex.
    sha256          text NOT NULL CHECK (sha256 ~ '^[0-9a-f]{64}$'),
    size            bigint NOT NULL,
    elf_sha256      text NOT NULL,
    task            text,
    reason          text,
    -- The start after the crash.
    boot            bigint NOT NULL,
    reported_at     timestamptz NOT NULL,
    -- When downloads of the last 24 hours began, for the limit of §19.3.
    downloads       timestamptz[] NOT NULL DEFAULT '{}',
    received_at     timestamptz,
    data            bytea,
    -- How many places in data held a secret and were overwritten.
    secrets_removed integer NOT NULL DEFAULT 0,
    PRIMARY KEY (device, sha256),
    CHECK ((data IS NULL) = (received_at IS NULL))
);
