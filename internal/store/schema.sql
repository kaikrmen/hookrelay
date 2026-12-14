CREATE TABLE IF NOT EXISTS sources (
    name       text PRIMARY KEY,
    secret     bytea NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS destinations (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    source     text NOT NULL REFERENCES sources (name) ON DELETE CASCADE,
    name       text NOT NULL,
    url        text NOT NULL,
    secret     bytea NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (source, name)
);

CREATE TABLE IF NOT EXISTS events (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    source      text NOT NULL REFERENCES sources (name) ON DELETE CASCADE,
    external_id text NOT NULL,
    payload     bytea NOT NULL,
    received_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (source, external_id)
);

CREATE INDEX IF NOT EXISTS events_recent ON events (source, received_at DESC);

CREATE TABLE IF NOT EXISTS deliveries (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    event_id        uuid NOT NULL REFERENCES events (id) ON DELETE CASCADE,
    destination_id  uuid NOT NULL REFERENCES destinations (id) ON DELETE CASCADE,
    status          text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'delivered', 'dead')),
    attempts        int NOT NULL DEFAULT 0,
    max_attempts    int NOT NULL,
    -- While an attempt is running this is the end of its lease, so a crashed
    -- worker's delivery becomes due again without any clean-up.
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    last_status     int NOT NULL DEFAULT 0,
    last_error      text NOT NULL DEFAULT '',
    updated_at      timestamptz NOT NULL DEFAULT now(),
    UNIQUE (event_id, destination_id)
);

CREATE TABLE IF NOT EXISTS attempts (
    delivery_id uuid NOT NULL REFERENCES deliveries (id) ON DELETE CASCADE,
    number      int NOT NULL,
    http_status int NOT NULL,
    error       text NOT NULL,
    duration_ms int NOT NULL,
    finished_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (delivery_id, number)
);

CREATE INDEX IF NOT EXISTS deliveries_due ON deliveries (next_attempt_at) WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS deliveries_destination ON deliveries (destination_id);
