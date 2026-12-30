-- Non-table objects on top of the shop dataset: a view, functions and a
-- trigger. Goes on top of shop.sql. Rerunnable.
DROP VIEW IF EXISTS order_totals;
DROP TRIGGER IF EXISTS trg_order_items_after_insert ON order_items;
DROP FUNCTION IF EXISTS order_items_add_to_total();
DROP FUNCTION IF EXISTS customer_spend(integer);
DROP PROCEDURE IF EXISTS cancel_order(integer);

CREATE VIEW order_totals AS
SELECT o.id AS order_id, c.email, o.status, sum(i.quantity * i.unit_price) AS total
FROM orders o
JOIN customers c ON c.id = o.customer_id
JOIN order_items i ON i.order_id = o.id
GROUP BY o.id, c.email, o.status;

CREATE FUNCTION order_items_add_to_total() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  UPDATE orders SET total = total + NEW.quantity * NEW.unit_price WHERE id = NEW.order_id;
  RETURN NEW;
END;
$$;

CREATE TRIGGER trg_order_items_after_insert AFTER INSERT ON order_items
FOR EACH ROW EXECUTE FUNCTION order_items_add_to_total();

CREATE FUNCTION customer_spend(p_customer_id integer) RETURNS numeric LANGUAGE sql STABLE AS $$
  SELECT coalesce(sum(total), 0) FROM orders WHERE customer_id = p_customer_id AND status <> 'cancelled';
$$;

CREATE PROCEDURE cancel_order(p_order_id integer) LANGUAGE sql AS $$
  UPDATE orders SET status = 'cancelled' WHERE id = p_order_id AND status = 'open';
$$;
