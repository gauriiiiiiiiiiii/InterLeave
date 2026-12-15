-- Resets the shop to a known state. Safe to run any number of times.
TRUNCATE coupons, orders RESTART IDENTITY;

INSERT INTO coupons (code, discount) VALUES ('SAVE50', 50);
