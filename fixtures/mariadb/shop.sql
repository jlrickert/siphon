-- Base dataset: a small shop with foreign keys. Rerunnable.
-- created_at values are spread back from 2026-01-01, a fixed date, so time
-- windows cut the same rows whenever the seed was loaded.
SET FOREIGN_KEY_CHECKS = 0;
DROP TABLE IF EXISTS order_items, orders, products, customers;
SET FOREIGN_KEY_CHECKS = 1;

CREATE TABLE customers (
  id INT UNSIGNED NOT NULL AUTO_INCREMENT,
  email VARCHAR(191) NOT NULL,
  name VARCHAR(100) NOT NULL,
  created_at DATETIME NOT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uq_customers_email (email)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE products (
  id INT UNSIGNED NOT NULL AUTO_INCREMENT,
  sku VARCHAR(32) NOT NULL,
  name VARCHAR(100) NOT NULL,
  price DECIMAL(10,2) NOT NULL,
  created_at DATETIME NOT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uq_products_sku (sku)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE orders (
  id INT UNSIGNED NOT NULL AUTO_INCREMENT,
  customer_id INT UNSIGNED NOT NULL,
  status ENUM('open','paid','shipped','cancelled') NOT NULL DEFAULT 'open',
  total DECIMAL(10,2) NOT NULL DEFAULT 0,
  created_at DATETIME NOT NULL,
  PRIMARY KEY (id),
  KEY ix_orders_created_at (created_at),
  CONSTRAINT fk_orders_customer FOREIGN KEY (customer_id) REFERENCES customers (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE order_items (
  id INT UNSIGNED NOT NULL AUTO_INCREMENT,
  order_id INT UNSIGNED NOT NULL,
  product_id INT UNSIGNED NOT NULL,
  quantity INT UNSIGNED NOT NULL,
  unit_price DECIMAL(10,2) NOT NULL,
  PRIMARY KEY (id),
  CONSTRAINT fk_items_order FOREIGN KEY (order_id) REFERENCES orders (id) ON DELETE CASCADE,
  CONSTRAINT fk_items_product FOREIGN KEY (product_id) REFERENCES products (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

INSERT INTO customers (email, name, created_at)
SELECT CONCAT('customer', seq, '@example.com'), CONCAT('Customer ', seq), TIMESTAMP('2026-01-01 00:00:00') - INTERVAL (seq * 3) DAY
FROM seq_1_to_50;

INSERT INTO products (sku, name, price, created_at)
SELECT CONCAT('SKU-', LPAD(seq, 4, '0')), CONCAT('Product ', seq), 5 + (seq * 7 % 190) + 0.99, TIMESTAMP('2026-01-01 00:00:00') - INTERVAL (seq * 5) DAY
FROM seq_1_to_30;

INSERT INTO orders (customer_id, status, created_at)
SELECT 1 + (seq * 7 % 50),
       ELT(1 + (seq % 4), 'open', 'paid', 'shipped', 'cancelled'),
       TIMESTAMP('2026-01-01 00:00:00') - INTERVAL seq DAY - INTERVAL (seq * 37 % 1440) MINUTE
FROM seq_1_to_400;

INSERT INTO order_items (order_id, product_id, quantity, unit_price)
SELECT o.id, p.id, 1 + ((o.id + n.seq) % 4), p.price
FROM orders o
JOIN seq_1_to_3 n
JOIN products p ON p.id = 1 + ((o.id * 11 + n.seq * 5) % 30);

UPDATE orders o
SET total = (SELECT SUM(quantity * unit_price) FROM order_items i WHERE i.order_id = o.id);
