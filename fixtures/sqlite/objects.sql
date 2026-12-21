-- Non-table objects on top of the shop dataset: views, one on another, a
-- trigger on a table and one on a view. Load shop.sql first. Rerunnable.
DROP VIEW IF EXISTS paid_totals;
DROP VIEW IF EXISTS order_totals;
DROP TRIGGER IF EXISTS trg_order_items_after_insert;

CREATE VIEW order_totals AS
SELECT o.id AS order_id, c.email, o.status, sum(i.quantity * i.unit_price) AS total
FROM orders o
JOIN customers c ON c.id = o.customer_id
JOIN order_items i ON i.order_id = o.id
GROUP BY o.id, c.email, o.status;

CREATE VIEW paid_totals AS
SELECT order_id, email, total FROM order_totals WHERE status = 'paid';

CREATE TRIGGER trg_order_items_after_insert AFTER INSERT ON order_items
BEGIN
  -- Keeps the order's total; a comment the move keeps too.
  UPDATE orders SET total = total + NEW.quantity * NEW.unit_price WHERE id = NEW.order_id;
END;

CREATE TRIGGER trg_paid_totals_delete INSTEAD OF DELETE ON paid_totals
BEGIN
  UPDATE orders SET status = 'cancelled' WHERE id = OLD.order_id;
END;
