-- One row for each order that was charged. The primary key is what makes a
-- second charge impossible, whichever worker asks for it.
CREATE TABLE IF NOT EXISTS charges (
    order_id    text PRIMARY KEY CHECK (order_id <> ''),
    cents       bigint NOT NULL CHECK (cents >= 0),
    charged_at  timestamptz NOT NULL DEFAULT now(),
    refunded_at timestamptz
);
