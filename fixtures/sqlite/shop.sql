-- Base dataset: a small shop with foreign keys. Rerunnable.
-- created_at values are spread back from 2026-01-01, a fixed date, so time
-- windows cut the same rows whenever the seed was loaded. They are text in
-- the form SQLite's date functions write, which is how a SQLite time is
-- compared.
PRAGMA foreign_keys = OFF;
DROP TABLE IF EXISTS order_items;
DROP TABLE IF EXISTS orders;
DROP TABLE IF EXISTS products;
DROP TABLE IF EXISTS customers;
PRAGMA foreign_keys = ON;

CREATE TABLE customers (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  email TEXT NOT NULL UNIQUE,
  name TEXT NOT NULL,
  created_at TEXT NOT NULL
);

CREATE TABLE products (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  sku TEXT NOT NULL UNIQUE,
  name TEXT NOT NULL,
  price NUMERIC NOT NULL,
  created_at TEXT NOT NULL
);

CREATE TABLE orders (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  customer_id INTEGER NOT NULL REFERENCES customers (id),
  status TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'paid', 'shipped', 'cancelled')),
  total NUMERIC NOT NULL DEFAULT 0,
  created_at TEXT NOT NULL
);
CREATE INDEX ix_orders_created_at ON orders (created_at);

CREATE TABLE order_items (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  order_id INTEGER NOT NULL REFERENCES orders (id) ON DELETE CASCADE,
  product_id INTEGER NOT NULL REFERENCES products (id),
  quantity INTEGER NOT NULL,
  unit_price NUMERIC NOT NULL
);

WITH RECURSIVE n(v) AS (SELECT 1 UNION ALL SELECT v + 1 FROM n WHERE v < 50)
INSERT INTO customers (email, name, created_at)
SELECT 'customer' || v || '@example.com', 'Customer ' || v, datetime('2026-01-01 00:00:00', '-' || (v * 3) || ' days') FROM n;

WITH RECURSIVE n(v) AS (SELECT 1 UNION ALL SELECT v + 1 FROM n WHERE v < 30)
INSERT INTO products (sku, name, price, created_at)
SELECT 'SKU-' || substr('0000' || v, -4), 'Product ' || v, 5 + (v * 7 % 190) + 0.99, datetime('2026-01-01 00:00:00', '-' || (v * 5) || ' days') FROM n;

WITH RECURSIVE n(v) AS (SELECT 1 UNION ALL SELECT v + 1 FROM n WHERE v < 400)
INSERT INTO orders (customer_id, status, created_at)
SELECT 1 + (v * 7 % 50),
       CASE v % 4 WHEN 0 THEN 'open' WHEN 1 THEN 'paid' WHEN 2 THEN 'shipped' ELSE 'cancelled' END,
       datetime('2026-01-01 00:00:00', '-' || v || ' days', '-' || (v * 37 % 1440) || ' minutes')
FROM n;

WITH RECURSIVE n(v) AS (SELECT 1 UNION ALL SELECT v + 1 FROM n WHERE v < 3)
INSERT INTO order_items (order_id, product_id, quantity, unit_price)
SELECT o.id, p.id, 1 + ((o.id + n.v) % 4), p.price
FROM orders o
CROSS JOIN n
JOIN products p ON p.id = 1 + ((o.id * 11 + n.v * 5) % 30)
ORDER BY o.id, n.v;

UPDATE orders
SET total = (SELECT sum(quantity * unit_price) FROM order_items i WHERE i.order_id = orders.id);
