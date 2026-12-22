CREATE TABLE products (
    id    text PRIMARY KEY,
    name  text NOT NULL,
    cents integer NOT NULL CHECK (cents > 0)
);

CREATE TABLE orders (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    customer   text NOT NULL,
    product    text NOT NULL REFERENCES products (id),
    quantity   integer NOT NULL,
    cents      integer NOT NULL,
    status     text NOT NULL,
    created_at timestamptz NOT NULL
);
