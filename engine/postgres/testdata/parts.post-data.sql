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

SET default_tablespace = '';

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
-- Name: mails; Type: MATERIALIZED VIEW DATA; Schema: public; Owner: -
--

REFRESH MATERIALIZED VIEW public.mails;


--
-- PostgreSQL database dump complete
--

\unrestrict token

