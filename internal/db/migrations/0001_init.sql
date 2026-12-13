-- One row per Firebase user. ver is the user's change counter: every saved change gets the next number,
-- so a phone asks for "everything after N". purged_ver: highest version of a deleted-item marker that was cleaned up.
CREATE TABLE users (
    uid        text PRIMARY KEY,
    email      text NOT NULL DEFAULT '',
    ver        bigint NOT NULL DEFAULT 0,
    purged_ver bigint NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT now(),
    seen_at    timestamptz NOT NULL DEFAULT now()
);

-- One row per synced item: col is the list (habits, notes, ...) or "meta"/"order", rid the item id.
-- A delete keeps the row with deleted = true and no data, so other phones learn about it.
CREATE TABLE records (
    uid        text NOT NULL REFERENCES users (uid) ON DELETE CASCADE,
    col        text NOT NULL,
    rid        text NOT NULL,
    ver        bigint NOT NULL,
    data       jsonb,
    deleted    boolean NOT NULL DEFAULT false,
    device     text NOT NULL DEFAULT '',
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (uid, col, rid)
);
CREATE INDEX records_uid_ver ON records (uid, ver);
CREATE INDEX records_tombstones ON records (updated_at) WHERE deleted;

-- Phones that can receive push. kind: fcm (Android, Firebase Cloud Messaging), expo (iOS through Expo's push service) or none.
CREATE TABLE devices (
    id         text PRIMARY KEY,
    uid        text NOT NULL REFERENCES users (uid) ON DELETE CASCADE,
    platform   text NOT NULL,
    kind       text NOT NULL,
    token      text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX devices_uid ON devices (uid);

-- Reminders a phone could not schedule itself (past its own limit). The server pushes each one once at its time.
CREATE TABLE reminders (
    id        bigserial PRIMARY KEY,
    device_id text NOT NULL REFERENCES devices (id) ON DELETE CASCADE,
    key       text NOT NULL,
    at        timestamptz NOT NULL,
    title     text NOT NULL,
    body      text NOT NULL,
    loud      boolean NOT NULL DEFAULT false,
    sent_at   timestamptz,
    UNIQUE (device_id, key)
);
CREATE INDEX reminders_due ON reminders (at) WHERE sent_at IS NULL;
