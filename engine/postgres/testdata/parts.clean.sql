--
-- PostgreSQL database dump
--

\restrict token

-- Dumped from database version 19.0 (Debian 19.0-2.pgdg13+1)
-- Dumped by pg_dump version 19.0 (Debian 19.0-2.pgdg13+1)

SET statement_timeout = 0;
SET lock_timeout = 0;
SET idle_in_transaction_session_timeout = 0;
SET transaction_timeout = 0;
SET client_encoding = 'UTF8';
SET standard_conforming_strings = on;
SELECT pg_catalog.set_config('search_path', '', false);
SET check_function_bodies = false;
SET xmloption = content;
SET client_min_messages = warning;
SET row_security = off;

DROP PUBLICATION IF EXISTS pub;
DROP POLICY IF EXISTS own ON public.orders;
ALTER TABLE IF EXISTS ONLY public.orders DROP CONSTRAINT IF EXISTS orders_customer_id_fkey;
ALTER TABLE IF EXISTS ONLY audit."Odd; Type: TABLE" DROP CONSTRAINT IF EXISTS "Odd; Type: TABLE_order_id_fkey";
DROP TRIGGER IF EXISTS orders_touch ON public.orders;
DROP TRIGGER IF EXISTS customers_touch ON public.customers;
DROP RULE IF EXISTS keep ON public.customers;
CREATE OR REPLACE VIEW public.grouped AS
SELECT
    NULL::integer AS id,
    NULL::public.price AS total,
    NULL::bigint AS count;
DROP STATISTICS IF EXISTS public.orders_stats;
DROP STATISTICS IF EXISTS public.customer_stats;
DROP INDEX IF EXISTS public.orders_state;
DROP INDEX IF EXISTS public.mails_email;
DROP INDEX IF EXISTS public.customers_secret;
ALTER TABLE IF EXISTS ONLY public.orders DROP CONSTRAINT IF EXISTS orders_pkey;
ALTER TABLE IF EXISTS ONLY public.ev_2 DROP CONSTRAINT IF EXISTS ev_2_pkey;
ALTER TABLE IF EXISTS ONLY public.ev_1 DROP CONSTRAINT IF EXISTS ev_1_pkey;
ALTER TABLE IF EXISTS ONLY public.ev DROP CONSTRAINT IF EXISTS ev_pkey;
ALTER TABLE IF EXISTS ONLY public.customers DROP CONSTRAINT IF EXISTS customers_pkey;
ALTER TABLE IF EXISTS ONLY public.customers DROP CONSTRAINT IF EXISTS customers_email_key;
ALTER TABLE IF EXISTS ONLY audit."Odd; Type: TABLE" DROP CONSTRAINT IF EXISTS "Odd; Type: TABLE_pkey";
ALTER TABLE IF EXISTS public.customers ALTER COLUMN id DROP DEFAULT;
DROP VIEW IF EXISTS public.plain_orders;
DROP MATERIALIZED VIEW IF EXISTS public.mails;
DROP TABLE IF EXISTS public.kid;
DROP TABLE IF EXISTS public.par;
DROP VIEW IF EXISTS public.grouped;
DROP TABLE IF EXISTS public.ev_2;
DROP TABLE IF EXISTS public.ev_1;
DROP TABLE IF EXISTS public.ev;
DROP SEQUENCE IF EXISTS public.customers_id_seq;
DROP VIEW IF EXISTS public.big_orders;
DROP VIEW IF EXISTS public.order_totals;
DROP TABLE IF EXISTS audit."Odd; Type: TABLE";
DROP AGGREGATE IF EXISTS public.total_of(numeric);
DROP FUNCTION IF EXISTS public.wipe();
DROP FUNCTION IF EXISTS public.touch();
DROP FUNCTION IF EXISTS public.tidy();
DROP FUNCTION IF EXISTS public.customer_of(o public.orders);
DROP TABLE IF EXISTS public.orders;
DROP TABLE IF EXISTS public.customers;
DROP SEQUENCE IF EXISTS public.shared_seq;
DROP PROCEDURE IF EXISTS public.close_all();
DROP TYPE IF EXISTS public.status;
DROP DOMAIN IF EXISTS public.price;
DROP EXTENSION IF EXISTS citext;
DROP SCHEMA IF EXISTS audit;
--
-- Name: audit; Type: SCHEMA; Schema: -; Owner: -
--

CREATE SCHEMA audit;


--
-- Name: citext; Type: EXTENSION; Schema: -; Owner: -
--

CREATE EXTENSION IF NOT EXISTS citext WITH SCHEMA public;


--
-- Name: EXTENSION citext; Type: COMMENT; Schema: -; Owner: -
--

COMMENT ON EXTENSION citext IS 'data type for case-insensitive character strings';


--
-- Name: price; Type: DOMAIN; Schema: public; Owner: -
--

CREATE DOMAIN public.price AS numeric(10,2)
	CONSTRAINT price_check CHECK ((VALUE >= (0)::numeric));


--
-- Name: status; Type: TYPE; Schema: public; Owner: -
--

CREATE TYPE public.status AS ENUM (
    'open',
    'paid'
);


--
-- Name: close_all(); Type: PROCEDURE; Schema: public; Owner: -
--

CREATE PROCEDURE public.close_all()
    LANGUAGE sql
    AS $$UPDATE orders SET state = 'paid'$$;


--
-- Name: shared_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public.shared_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


SET default_tablespace = '';

SET default_table_access_method = heap;

--
-- Name: customers; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.customers (
    id integer NOT NULL,
    email public.citext,
    secret text DEFAULT 'it''s; "odd"'::text,
    n bigint DEFAULT nextval('public.shared_seq'::regclass)
);


--
-- Name: COLUMN customers.secret; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON COLUMN public.customers.secret IS 'a secret; really';


--
-- Name: orders; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.orders (
    id integer NOT NULL,
    customer_id integer,
    state public.status DEFAULT 'open'::public.status,
    total public.price,
    ref bigint DEFAULT nextval('public.shared_seq'::regclass)
);


--
-- Name: customer_of(public.orders); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.customer_of(o public.orders) RETURNS SETOF public.customers
    LANGUAGE sql
    AS $$SELECT * FROM customers WHERE id = o.customer_id$$;


--
-- Name: tidy(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.tidy() RETURNS integer
    LANGUAGE sql
    BEGIN ATOMIC
 DELETE FROM public.orders
   WHERE (orders.total IS NULL);
 SELECT 1;
END;


--
-- Name: touch(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.touch() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  -- nothing; the next lines only look like an entry
--
-- Name: customers; Type: TABLE; Schema: public; Owner: -
--

  RETURN NEW;
END $$;


--
-- Name: wipe(); Type: FUNCTION; Schema: public; Owner: -
--

CREATE FUNCTION public.wipe() RETURNS integer
    LANGUAGE sql
    BEGIN ATOMIC
 DELETE FROM public.customers;
 SELECT 1;
END;


--
-- Name: total_of(numeric); Type: AGGREGATE; Schema: public; Owner: -
--

CREATE AGGREGATE public.total_of(numeric) (
    SFUNC = numeric_add,
    STYPE = numeric
);


--
-- Name: Odd; Type: TABLE; Type: TABLE; Schema: audit; Owner: -
--

CREATE TABLE audit."Odd; Type: TABLE" (
    id integer NOT NULL,
    order_id integer
);


--
-- Name: order_totals; Type: VIEW; Schema: public; Owner: -
--

CREATE VIEW public.order_totals AS
 SELECT o.id,
    c.email,
    o.total
   FROM (public.orders o
     JOIN public.customers c ON ((c.id = o.customer_id)));


--
-- Name: VIEW order_totals; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON VIEW public.order_totals IS 'totals';


--
-- Name: big_orders; Type: VIEW; Schema: public; Owner: -
--

CREATE VIEW public.big_orders AS
 SELECT id,
    total
   FROM public.order_totals
  WHERE ((total)::numeric > (100)::numeric);


--
-- Name: customers_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public.customers_id_seq
    AS integer
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: customers_id_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public.customers_id_seq OWNED BY public.customers.id;


--
-- Name: ev; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.ev (
    id integer NOT NULL,
    y integer NOT NULL
)
PARTITION BY RANGE (y);


--
-- Name: ev_1; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.ev_1 (
    id integer CONSTRAINT ev_id_not_null NOT NULL,
    y integer CONSTRAINT ev_y_not_null NOT NULL
);


--
-- Name: ev_2; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.ev_2 (
    id integer CONSTRAINT ev_id_not_null NOT NULL,
    y integer CONSTRAINT ev_y_not_null NOT NULL
);


--
-- Name: grouped; Type: VIEW; Schema: public; Owner: -
--

CREATE VIEW public.grouped AS
SELECT
    NULL::integer AS id,
    NULL::public.price AS total,
    NULL::bigint AS count;


--
-- Name: par; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.par (
    id integer
);


--
-- Name: kid; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.kid (
    extra text
)
INHERITS (public.par);


--
-- Name: mails; Type: MATERIALIZED VIEW; Schema: public; Owner: -
--

CREATE MATERIALIZED VIEW public.mails AS
 SELECT email
   FROM public.customers
  WITH NO DATA;


--
-- Name: orders_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

ALTER TABLE public.orders ALTER COLUMN id ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME public.orders_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);


--
-- Name: plain_orders; Type: VIEW; Schema: public; Owner: -
--

CREATE VIEW public.plain_orders AS
 SELECT id,
    state
   FROM public.orders;


--
-- Name: ev_1; Type: TABLE ATTACH; Schema: public; Owner: -
--

ALTER TABLE ONLY public.ev ATTACH PARTITION public.ev_1 FOR VALUES FROM (0) TO (10);


--
-- Name: ev_2; Type: TABLE ATTACH; Schema: public; Owner: -
--

ALTER TABLE ONLY public.ev ATTACH PARTITION public.ev_2 FOR VALUES FROM (10) TO (20);


--
-- Name: customers id; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.customers ALTER COLUMN id SET DEFAULT nextval('public.customers_id_seq'::regclass);


--
-- Name: Odd; Type: TABLE Odd; Type: TABLE_pkey; Type: CONSTRAINT; Schema: audit; Owner: -
--

ALTER TABLE ONLY audit."Odd; Type: TABLE"
    ADD CONSTRAINT "Odd; Type: TABLE_pkey" PRIMARY KEY (id);


--
-- Name: customers customers_email_key; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.customers
    ADD CONSTRAINT customers_email_key UNIQUE (email);


--
-- Name: customers customers_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.customers
    ADD CONSTRAINT customers_pkey PRIMARY KEY (id);


--
-- Name: ev ev_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.ev
    ADD CONSTRAINT ev_pkey PRIMARY KEY (id, y);


--
-- Name: ev_1 ev_1_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.ev_1
    ADD CONSTRAINT ev_1_pkey PRIMARY KEY (id, y);


--
-- Name: ev_2 ev_2_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.ev_2
    ADD CONSTRAINT ev_2_pkey PRIMARY KEY (id, y);


--
-- Name: orders orders_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.orders
    ADD CONSTRAINT orders_pkey PRIMARY KEY (id);


--
-- Name: customers_secret; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX customers_secret ON public.customers USING btree (secret);


--
-- Name: mails_email; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX mails_email ON public.mails USING btree (email);


--
-- Name: orders_state; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX orders_state ON public.orders USING btree (state);


--
-- Name: ev_1_pkey; Type: INDEX ATTACH; Schema: public; Owner: -
--

ALTER INDEX public.ev_pkey ATTACH PARTITION public.ev_1_pkey;


--
-- Name: ev_2_pkey; Type: INDEX ATTACH; Schema: public; Owner: -
--

ALTER INDEX public.ev_pkey ATTACH PARTITION public.ev_2_pkey;


--
-- Name: customer_stats; Type: STATISTICS; Schema: public; Owner: -
--

CREATE STATISTICS public.customer_stats ON email, secret FROM public.customers;


--
-- Name: orders_stats; Type: STATISTICS; Schema: public; Owner: -
--

CREATE STATISTICS public.orders_stats ON customer_id, state FROM public.orders;


--
-- Name: grouped _RETURN; Type: RULE; Schema: public; Owner: -
--

CREATE OR REPLACE VIEW public.grouped AS
 SELECT o.id,
    o.total,
    count(*) AS count
   FROM (public.orders o
     LEFT JOIN public.customers c ON (true))
  GROUP BY o.id;


--
-- Name: customers keep; Type: RULE; Schema: public; Owner: -
--

CREATE RULE keep AS
    ON DELETE TO public.customers DO INSTEAD NOTHING;


--
-- Name: customers customers_touch; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER customers_touch BEFORE UPDATE ON public.customers FOR EACH ROW EXECUTE FUNCTION public.touch();


--
-- Name: orders orders_touch; Type: TRIGGER; Schema: public; Owner: -
--

CREATE TRIGGER orders_touch BEFORE UPDATE ON public.orders FOR EACH ROW EXECUTE FUNCTION public.touch();


--
-- Name: Odd; Type: TABLE Odd; Type: TABLE_order_id_fkey; Type: FK CONSTRAINT; Schema: audit; Owner: -
--

ALTER TABLE ONLY audit."Odd; Type: TABLE"
    ADD CONSTRAINT "Odd; Type: TABLE_order_id_fkey" FOREIGN KEY (order_id) REFERENCES public.orders(id);


--
-- Name: orders orders_customer_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.orders
    ADD CONSTRAINT orders_customer_id_fkey FOREIGN KEY (customer_id) REFERENCES public.customers(id);


--
-- Name: orders; Type: ROW SECURITY; Schema: public; Owner: -
--

ALTER TABLE public.orders ENABLE ROW LEVEL SECURITY;

--
-- Name: orders own; Type: POLICY; Schema: public; Owner: -
--

CREATE POLICY own ON public.orders USING ((customer_id IN ( SELECT customers.id
   FROM public.customers)));


--
-- Name: POLICY own ON orders; Type: COMMENT; Schema: public; Owner: -
--

COMMENT ON POLICY own ON public.orders IS 'seen by its customer';


--
-- Name: pub; Type: PUBLICATION; Schema: -; Owner: -
--

CREATE PUBLICATION pub WITH (publish = 'insert, update, delete, truncate');


--
-- Name: pub customers; Type: PUBLICATION TABLE; Schema: public; Owner: -
--

ALTER PUBLICATION pub ADD TABLE ONLY public.customers;


--
-- Name: pub orders; Type: PUBLICATION TABLE; Schema: public; Owner: -
--

ALTER PUBLICATION pub ADD TABLE ONLY public.orders;


--
-- PostgreSQL database dump complete
--

\unrestrict token

