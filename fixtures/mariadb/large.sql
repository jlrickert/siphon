-- A table big enough to exercise chunking and parallel jobs: 300,000 rows
-- with a single integer primary key, dated back from 2026-01-01. Rerunnable.
DROP TABLE IF EXISTS events;

CREATE TABLE events (
  id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  customer_id INT UNSIGNED NOT NULL,
  kind VARCHAR(20) NOT NULL,
  payload VARCHAR(255) NOT NULL,
  created_at DATETIME NOT NULL,
  PRIMARY KEY (id),
  KEY ix_events_created_at (created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

INSERT INTO events (customer_id, kind, payload, created_at)
SELECT 1 + (seq % 50),
       ELT(1 + (seq % 5), 'view', 'click', 'cart', 'purchase', 'refund'),
       REPEAT(MD5(seq), 6),
       TIMESTAMP('2026-01-01 00:00:00') - INTERVAL seq MINUTE
FROM seq_1_to_300000;
