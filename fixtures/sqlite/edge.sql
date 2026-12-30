-- Awkward data: identifiers that need quoting, blobs, 4-byte UTF-8, control
-- characters, NULLs and empty tables. Rerunnable.
DROP TABLE IF EXISTS "odd name-with spaces";
DROP TABLE IF EXISTS empty_table;

CREATE TABLE "odd name-with spaces" (
  id INTEGER PRIMARY KEY,
  "select" TEXT,
  "double""quote" TEXT,
  blob_col BLOB,
  emoji TEXT,
  json_col TEXT,
  real_col REAL
);

INSERT INTO "odd name-with spaces" VALUES
  (1, 'plain', 'x', x'00ff10200d0a1a27225c', '🦀 crab', '{"a": [1, 2, 3]}', 0.1),
  (2, NULL, NULL, NULL, NULL, NULL, NULL),
  (3, 'quote '' and "double" and \ backslash', 'line' || char(10) || 'break' || char(13) || char(10) || 'crlf', x'', 'tab' || char(9) || 'here', '[]', 1e300),
  (4, '', '-- not a comment; not the end', x'0d', '日本語', 'null', -0.000001);

CREATE TABLE empty_table (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  note TEXT
);
