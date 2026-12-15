CREATE TABLE coupons (
    code     text PRIMARY KEY,
    used     boolean NOT NULL DEFAULT false,
    discount integer NOT NULL
);

CREATE TABLE orders (
    id          bigserial PRIMARY KEY,
    user_id     bigint NOT NULL,
    coupon_code text,
    amount      integer NOT NULL
);
