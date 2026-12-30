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
-- PostgreSQL database dump complete
--

\unrestrict token

