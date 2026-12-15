CREATE TABLE coupons (
    code     text PRIMARY KEY,
    used     boolean NOT NULL DEFAULT false,
    discount integer NOT NULL
);

CREATE TABLE products (
    id    bigint PRIMARY KEY,
    stock integer NOT NULL
);

CREATE TABLE orders (
    id          bigserial PRIMARY KEY,
    user_id     bigint NOT NULL,
    product_id  bigint,
    coupon_code text,
    amount      integer NOT NULL,
    refunded    boolean NOT NULL DEFAULT false
);

CREATE TABLE wallets (
    user_id bigint PRIMARY KEY,
    balance integer NOT NULL
);

CREATE TABLE doctors (
    id       bigint PRIMARY KEY,
    shift_id bigint NOT NULL,
    on_call  boolean NOT NULL
);

-- The fix for the signup race is the unique index, so each API version needs
-- its own table.
CREATE TABLE users_v1 (
    id       bigserial PRIMARY KEY,
    username text NOT NULL
);

CREATE TABLE users_v2 (
    id       bigserial PRIMARY KEY,
    username text NOT NULL UNIQUE
);
