-- Resets the shop to a known state. Safe to run any number of times.
TRUNCATE coupons, products, orders, wallets, doctors, users_v1, users_v2 RESTART IDENTITY;

-- The rows that the confirm scenarios in interleave.yaml use.
INSERT INTO coupons (code, discount) VALUES ('SAVE50', 50);
INSERT INTO products (id, stock) VALUES (1, 1);
INSERT INTO wallets (user_id, balance) VALUES (1, 100), (2, 100), (3, 100);
INSERT INTO doctors (id, shift_id, on_call) VALUES (1, 1, true), (2, 1, true);
INSERT INTO orders (user_id, amount) VALUES (1, 50);

-- Rows 1001 and up belong to the load generator.
INSERT INTO coupons (code, discount) SELECT 'LOAD-' || n, 10 FROM generate_series(1001, 2000) n;
INSERT INTO products (id, stock) SELECT n, 5 FROM generate_series(1001, 2000) n;
INSERT INTO wallets (user_id, balance) SELECT n, 100 FROM generate_series(1001, 2001) n;
INSERT INTO doctors (id, shift_id, on_call) SELECT 2 * n + i, n, true FROM generate_series(1001, 2000) n, generate_series(0, 1) i;
INSERT INTO orders (id, user_id, amount) SELECT n, n, 5 FROM generate_series(1001, 2000) n;
SELECT setval('orders_id_seq', 10000);
