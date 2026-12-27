-- btree_gist lets an exclusion constraint compare flight_id with "=".
CREATE EXTENSION IF NOT EXISTS btree_gist;

-- A flight is one departure. The same number flies on many days.
CREATE TABLE flights (
    id          text PRIMARY KEY DEFAULT gen_random_uuid() CHECK (id <> ''),
    number      text NOT NULL CHECK (number <> ''),
    origin      text NOT NULL,
    destination text NOT NULL,
    departure   timestamptz NOT NULL,
    UNIQUE (number, departure)
);
CREATE INDEX ON flights (departure);

-- A cabin is a block of rows, six seats each, whose seats cost the same.
CREATE TABLE cabins (
    flight_id        text NOT NULL REFERENCES flights ON DELETE CASCADE,
    name             text NOT NULL,
    first_row        int NOT NULL CHECK (first_row >= 1),
    last_row         int NOT NULL CHECK (last_row BETWEEN first_row AND 99),
    seat_price_cents bigint NOT NULL CHECK (seat_price_cents >= 0),
    PRIMARY KEY (flight_id, first_row),
    -- A row in two cabins would have two prices.
    CONSTRAINT cabins_do_not_overlap
        EXCLUDE USING gist (flight_id WITH =, int4range(first_row, last_row, '[]') WITH &&)
);

CREATE TABLE bags (
    flight_id    text NOT NULL REFERENCES flights ON DELETE CASCADE,
    id           text NOT NULL CHECK (id <> ''),
    name         text NOT NULL,
    price_cents  bigint NOT NULL CHECK (price_cents >= 0),
    max_per_seat int NOT NULL CHECK (max_per_seat BETWEEN 1 AND 10),
    PRIMARY KEY (flight_id, id)
);
