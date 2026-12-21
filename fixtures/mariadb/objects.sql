-- Objects other than tables on top of the shop dataset (shop.sql): views, a
-- trigger, a procedure, functions and an event. Load shop.sql first.
-- Rerunnable, and loaded with the client's --comments, so the comments in
-- the bodies reach the server.
DROP VIEW IF EXISTS customer_spending;
DROP VIEW IF EXISTS order_totals;
DROP TRIGGER IF EXISTS trg_order_items_after_insert;
DROP PROCEDURE IF EXISTS cancel_order;
DROP FUNCTION IF EXISTS customer_spend;
DROP FUNCTION IF EXISTS open_order_total;
DROP EVENT IF EXISTS ev_cancel_stale_orders;

CREATE VIEW order_totals AS
SELECT o.id AS order_id, c.email, o.status, SUM(i.quantity * i.unit_price) AS total
FROM orders o
JOIN customers c ON c.id = o.customer_id
JOIN order_items i ON i.order_id = o.id
GROUP BY o.id, c.email, o.status;

DELIMITER //

CREATE TRIGGER trg_order_items_after_insert AFTER INSERT ON order_items
FOR EACH ROW
BEGIN
  UPDATE orders SET total = total + NEW.quantity * NEW.unit_price WHERE id = NEW.order_id;
END//

CREATE PROCEDURE cancel_order(IN p_order_id INT UNSIGNED)
BEGIN
  -- only an open order can be cancelled
  UPDATE orders SET status = 'cancelled' WHERE id = p_order_id AND status = 'open'; /* shipped ones stay */
END//

CREATE FUNCTION customer_spend(p_customer_id INT UNSIGNED) RETURNS DECIMAL(12,2)
READS SQL DATA
BEGIN
  RETURN (SELECT COALESCE(SUM(total), 0) FROM orders WHERE customer_id = p_customer_id AND status <> 'cancelled');
END//

-- A function that reads a view, and below a view that calls a function:
-- neither kind can simply go first.
CREATE FUNCTION open_order_total() RETURNS DECIMAL(14,2)
READS SQL DATA
BEGIN
  RETURN (SELECT COALESCE(SUM(total), 0) FROM order_totals WHERE status = 'open');
END//

CREATE EVENT ev_cancel_stale_orders
ON SCHEDULE EVERY 1 DAY
DISABLE
DO
  UPDATE orders SET status = 'cancelled' WHERE status = 'open' AND created_at < NOW() - INTERVAL 90 DAY//

DELIMITER ;

CREATE VIEW customer_spending AS
SELECT c.id AS customer_id, c.email, customer_spend(c.id) AS spend
FROM customers c;
