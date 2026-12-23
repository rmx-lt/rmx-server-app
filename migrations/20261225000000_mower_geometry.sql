-- +goose Up
-- The geometry of each mower (wiki Mower-Protocol §8, wiki Server-App "Geometry").
CREATE TABLE mower_geometry (
    device     text PRIMARY KEY REFERENCES devices (name) ON DELETE CASCADE,
    -- mower: its own values. default: values of the server, which a user can edit.
    source     text NOT NULL CHECK (source IN ('mower', 'default')),
    doc        jsonb NOT NULL,
    -- The firmware of the last answer; another one in the state makes the server ask again.
    firmware   text NOT NULL,
    updated_at timestamptz NOT NULL,
    -- The login name, as text: the values stay when the user is deleted.
    edited_by  text
);
