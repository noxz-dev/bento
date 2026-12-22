CREATE TABLE IF NOT EXISTS order_events (
    order_id String,
    name     LowCardinality(String),
    customer String,
    cents    Int64,
    at       DateTime64(3, 'UTC')
) ENGINE = MergeTree ORDER BY (order_id, at);
