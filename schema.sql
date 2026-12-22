CREATE EXTENSION IF NOT EXISTS btree_gist WITH SCHEMA public;

CREATE TABLE IF NOT EXISTS lanes (
    id bigint PRIMARY KEY,
    name text NOT NULL UNIQUE
);

CREATE TABLE IF NOT EXISTS bookings (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    lane_id bigint NOT NULL REFERENCES lanes(id),
    staff_label text NOT NULL CHECK (length(staff_label) BETWEEN 1 AND 80),
    starts_at timestamptz NOT NULL,
    ends_at timestamptz NOT NULL,
    released_at timestamptz,
    occupied_until timestamptz NOT NULL,
    CHECK (starts_at < ends_at),
    CHECK (starts_at <= occupied_until AND occupied_until <= ends_at),
    CHECK (occupied_until = greatest(starts_at, least(ends_at, coalesce(released_at, ends_at)))),
    CONSTRAINT no_lane_overlap EXCLUDE USING gist (
        lane_id WITH =,
        tstzrange(starts_at, occupied_until, '[)') WITH &&
    )
);

INSERT INTO lanes (id, name) VALUES (1, 'Lane 1'), (2, 'Lane 2'), (3, 'Lane 3')
ON CONFLICT (id) DO NOTHING;
