CREATE TABLE IF NOT EXISTS orders (
  id INT PRIMARY KEY,
  sku VARCHAR(64) NOT NULL,
  qty INT NOT NULL
);
INSERT INTO orders (id, sku, qty) VALUES
  (1, 'demo-sku-1', 10),
  (2, 'demo-sku-2', 20);

CREATE TABLE orders_legacy (
  id INT PRIMARY KEY
);
INSERT INTO orders_legacy (id) VALUES (1), (2);
