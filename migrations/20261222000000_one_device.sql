-- +goose Up
-- A mower is one device with one set of topics (wiki Mower-Protocol 0.5, §3),
-- so nothing here is kept per board any more. The data of the two boards is
-- dropped, not converted: metrics, events and commands of the two have
-- colliding names and boot counters, and the project is in development.
--
-- devices: one row per device name seen on a topic, with its last retained
--   status and state, and the last boot counter seen in any message.
-- The other tables are those of 20261115000000_mower_init.sql and
-- 20261116000000_commands.sql without the column board.

DROP TABLE commands;
DROP TABLE ntrip_sent;
DROP TABLE telemetry;
DROP TABLE metric_latest;
DROP TABLE device_events;
DROP TABLE catalogues;
DROP TABLE catalogue_parts;
DROP TABLE board_state;
DROP TABLE devices;

CREATE TABLE devices (
    name              text PRIMARY KEY CHECK (name ~ '^[A-Za-z0-9_-]{1,64}$'),
    first_seen_at     timestamptz NOT NULL DEFAULT now(),
    last_seen_at      timestamptz NOT NULL DEFAULT now(),
    -- The retained status; null before the first.
    status            text CHECK (status IN ('online', 'offline')),
    status_at         timestamptz,
    -- Last boot counter seen in any message; null before the first.
    boot              bigint,
    boot_seen_at      timestamptz,
    -- Last state message, as published; null if none arrived.
    state             jsonb CHECK (jsonb_typeof(state) = 'object'),
    state_received_at timestamptz
);

CREATE TABLE catalogue_parts (
    device      text NOT NULL REFERENCES devices (name) ON DELETE CASCADE,
    -- 'index' or a part name.
    part        text NOT NULL CHECK (part ~ '^[a-z0-9_-]{1,32}$'),
    revision    bigint NOT NULL,
    doc         jsonb NOT NULL CHECK (jsonb_typeof(doc) = 'object'),
    received_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (device, part)
);

CREATE TABLE catalogues (
    device      text PRIMARY KEY REFERENCES devices (name) ON DELETE CASCADE,
    revision    bigint NOT NULL,
    -- The assembled catalogue (api.Catalogue).
    doc         jsonb NOT NULL CHECK (jsonb_typeof(doc) = 'object'),
    updated_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE device_events (
    device      text NOT NULL REFERENCES devices (name) ON DELETE CASCADE,
    boot        bigint NOT NULL,
    seq         bigint NOT NULL,
    time        timestamptz NOT NULL,
    event       text NOT NULL,
    -- The event's fields besides time, boot, seq and event.
    data        jsonb NOT NULL CHECK (jsonb_typeof(data) = 'object'),
    received_at timestamptz NOT NULL DEFAULT now(),
    -- An event whose boot and seq the server has seen is dropped (wiki Mower-Protocol §7.3).
    PRIMARY KEY (device, boot, seq)
);

CREATE INDEX device_events_time_idx ON device_events (device, time DESC);

CREATE TABLE metric_latest (
    device  text NOT NULL REFERENCES devices (name) ON DELETE CASCADE,
    metric  text NOT NULL,
    time    timestamptz NOT NULL,
    boot    bigint NOT NULL,
    -- A bool is 0 or 1, an enum its index; null when the mower said it is not known.
    value   double precision,
    PRIMARY KEY (device, metric)
);

-- Time series by metric name. No foreign key: a hypertable row is written for
-- every value, and old data may outlive a device row. A counter's value is
-- the count since boot; boot says which start it counts from.
-- Chunks are daily and compressed after a day. There is no retention policy yet.
CREATE TABLE telemetry (
    time   timestamptz NOT NULL,
    device text NOT NULL,
    metric text NOT NULL,
    boot   bigint NOT NULL,
    value  double precision NOT NULL
);

SELECT create_hypertable('telemetry', by_range('time', INTERVAL '1 day'));

CREATE INDEX telemetry_series_idx ON telemetry (device, metric, time DESC);

ALTER TABLE telemetry SET (
    timescaledb.compress,
    timescaledb.compress_segmentby = 'device, metric',
    timescaledb.compress_orderby = 'time DESC'
);

SELECT add_compression_policy('telemetry', INTERVAL '1 day');

CREATE TABLE commands (
    id          text PRIMARY KEY CHECK (id ~ '^[A-Za-z0-9_-]{1,64}$'),
    device      text NOT NULL REFERENCES devices (name) ON DELETE CASCADE,
    cmd         text NOT NULL,
    params      jsonb NOT NULL CHECK (jsonb_typeof(params) = 'object'),
    -- sent: no ack yet. accepted: running. done / failed: the final ack.
    -- unknown: no ack after the last resend, or the server restarted while the command was open.
    state       text NOT NULL CHECK (state IN ('sent', 'accepted', 'done', 'failed', 'unknown')),
    error       text,
    message     text,
    result      jsonb,
    attempts    integer NOT NULL DEFAULT 1,
    requested_by text,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    finished_at timestamptz
);

CREATE INDEX commands_device_idx ON commands (device, created_at DESC);
-- The open commands of a device, for the boot check and the restart of the server.
CREATE INDEX commands_open_idx ON commands (device) WHERE state IN ('sent', 'accepted');

-- Per device, a keyed fingerprint of the caster settings the mower
-- acknowledged. It is not the password and cannot be turned back into it.
CREATE TABLE ntrip_sent (
    device      text PRIMARY KEY REFERENCES devices (name) ON DELETE CASCADE,
    fingerprint text NOT NULL,
    sent_at     timestamptz NOT NULL DEFAULT now()
);
