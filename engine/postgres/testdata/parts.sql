-- Tables that hang together in every way a dump has to be taken apart by.
-- customers is the one the tests leave out.
CREATE EXTENSION IF NOT EXISTS citext;
CREATE SCHEMA audit;
CREATE TYPE status AS ENUM ('open', 'paid');
CREATE DOMAIN price AS numeric(10,2) CHECK (VALUE >= 0);
CREATE SEQUENCE shared_seq;
CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $f$
BEGIN
  -- nothing; the next lines only look like an entry
--
-- Name: customers; Type: TABLE; Schema: public; Owner: -
--

  RETURN NEW;
END $f$;
CREATE TABLE customers (id serial PRIMARY KEY, email citext UNIQUE, secret text DEFAULT 'it''s; "odd"', n bigint DEFAULT nextval('shared_seq'));
CREATE TABLE orders (id integer GENERATED ALWAYS AS IDENTITY PRIMARY KEY, customer_id integer REFERENCES customers, state status DEFAULT 'open', total price, ref bigint DEFAULT nextval('shared_seq'));
CREATE TABLE audit."Odd; Type: TABLE" (id integer PRIMARY KEY, order_id integer REFERENCES orders);
CREATE INDEX orders_state ON orders (state);
CREATE INDEX customers_secret ON customers (secret);
CREATE VIEW order_totals AS SELECT o.id, c.email, o.total FROM orders o JOIN customers c ON c.id = o.customer_id;
CREATE VIEW big_orders AS SELECT id, total FROM order_totals WHERE total > 100;
CREATE VIEW plain_orders AS SELECT id, state FROM orders;
CREATE VIEW grouped AS SELECT o.id, o.total, count(*) FROM orders o LEFT JOIN customers c ON true GROUP BY o.id;
CREATE MATERIALIZED VIEW mails AS SELECT email FROM customers;
CREATE UNIQUE INDEX mails_email ON mails (email);
CREATE FUNCTION customer_of(o orders) RETURNS SETOF customers LANGUAGE sql AS 'SELECT * FROM customers WHERE id = o.customer_id';
CREATE FUNCTION tidy() RETURNS integer LANGUAGE sql BEGIN ATOMIC DELETE FROM orders WHERE total IS NULL; SELECT 1; END;
CREATE FUNCTION wipe() RETURNS integer LANGUAGE sql BEGIN ATOMIC DELETE FROM customers; SELECT 1; END;
CREATE TRIGGER orders_touch BEFORE UPDATE ON orders FOR EACH ROW EXECUTE FUNCTION touch();
CREATE TRIGGER customers_touch BEFORE UPDATE ON customers FOR EACH ROW EXECUTE FUNCTION touch();
ALTER TABLE orders ENABLE ROW LEVEL SECURITY;
CREATE POLICY own ON orders USING (customer_id IN (SELECT id FROM customers));
COMMENT ON POLICY own ON orders IS 'seen by its customer';
COMMENT ON COLUMN customers.secret IS 'a secret; really';
COMMENT ON VIEW order_totals IS 'totals';
CREATE RULE keep AS ON DELETE TO customers DO INSTEAD NOTHING;
CREATE STATISTICS orders_stats ON state, customer_id FROM orders;
CREATE STATISTICS customer_stats ON email, secret FROM customers;
CREATE TABLE ev (id int, y int, PRIMARY KEY (id, y)) PARTITION BY RANGE (y);
CREATE TABLE ev_1 PARTITION OF ev FOR VALUES FROM (0) TO (10);
CREATE TABLE ev_2 PARTITION OF ev FOR VALUES FROM (10) TO (20);
CREATE TABLE par (id int); CREATE TABLE kid (extra text) INHERITS (par);
CREATE PUBLICATION pub FOR TABLE orders, customers;
CREATE PROCEDURE close_all() LANGUAGE sql AS 'UPDATE orders SET state = ''paid''';
CREATE AGGREGATE public.total_of(numeric) (SFUNC = numeric_add, STYPE = numeric);
INSERT INTO customers (email, secret) SELECT 'c' || g || '@example.com', 's' || g FROM generate_series(1, 20) g;
INSERT INTO orders (customer_id, total) SELECT 1 + g % 20, g FROM generate_series(1, 200) g;
INSERT INTO ev SELECT g, g FROM generate_series(0, 19) g;
INSERT INTO kid VALUES (1, 'x');
INSERT INTO audit."Odd; Type: TABLE" VALUES (1, 1);
REFRESH MATERIALIZED VIEW mails;
