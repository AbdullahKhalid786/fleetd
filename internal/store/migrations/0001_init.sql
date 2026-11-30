-- Devices and leases (docs/spec.md section 5).

CREATE TABLE devices (
    id                   text PRIMARY KEY,
    model                text        NOT NULL,
    host_id              text        NOT NULL DEFAULT '',
    labels               jsonb       NOT NULL DEFAULT '{}',
    state                text        NOT NULL
        CHECK (state IN ('AVAILABLE', 'LEASED', 'RECOVERING', 'QUARANTINED', 'OFFLINE')),
    -- Incremented when the device enters LEASED and again when it leaves it.
    fencing_token        bigint      NOT NULL DEFAULT 0,
    consecutive_failures int         NOT NULL DEFAULT 0,
    -- Set by Release(mark_dirty); the next recovery reflashes first.
    needs_reflash        boolean     NOT NULL DEFAULT false,
    last_used_at         timestamptz,
    last_heartbeat       timestamptz
);

CREATE TABLE leases (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    device_id     text        NOT NULL REFERENCES devices (id),
    owner         text        NOT NULL,
    fencing_token bigint      NOT NULL,
    created_at    timestamptz NOT NULL,
    expires_at    timestamptz NOT NULL,
    released_at   timestamptz
);

-- At most one active lease per device, enforced by the database itself.
CREATE UNIQUE INDEX leases_one_active_per_device ON leases (device_id) WHERE released_at IS NULL;

-- A fencing token is never issued twice for the same device.
CREATE UNIQUE INDEX leases_device_token ON leases (device_id, fencing_token);

-- The reaper scans active leases by expiry.
CREATE INDEX leases_active_expiry ON leases (expires_at) WHERE released_at IS NULL;
