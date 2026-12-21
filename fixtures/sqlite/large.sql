-- A table big enough to matter: 300,000 rows. Rerunnable.
-- created_at values count back a minute a row from 2026-01-01, a fixed date.
DROP TABLE IF EXISTS events;

CREATE TABLE events (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  customer_id INTEGER NOT NULL,
  kind TEXT NOT NULL,
  payload TEXT NOT NULL,
  created_at TEXT NOT NULL
);
CREATE INDEX ix_events_created_at ON events (created_at);

WITH RECURSIVE n(v) AS (SELECT 1 UNION ALL SELECT v + 1 FROM n WHERE v < 300000)
INSERT INTO events (customer_id, kind, payload, created_at)
SELECT 1 + (v % 50),
       CASE v % 5 WHEN 0 THEN 'view' WHEN 1 THEN 'click' WHEN 2 THEN 'cart' WHEN 3 THEN 'purchase' ELSE 'refund' END,
       printf('%064x%064x%064x', v * 2654435761 % 4294967296, v * 40503 % 65536, v),
       datetime('2026-01-01 00:00:00', '-' || v || ' minutes')
FROM n;
