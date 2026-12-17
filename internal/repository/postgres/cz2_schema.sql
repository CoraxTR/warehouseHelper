-- «Честный знак 2.0»: заказы и отсканированные коды маркировки.
-- Применить до первого запуска: psql -f cz2_schema.sql (или DataGrip).

DROP TABLE IF EXISTS cz2_codes;
DROP TABLE IF EXISTS cz2_orders;

CREATE TABLE cz2_orders (
    id         BIGSERIAL PRIMARY KEY,
    order_uuid TEXT NOT NULL,   -- uuid заказа МойСклада (из ссылки customerorder/<uuid>)
    order_name TEXT NOT NULL    -- номер заказа (name в МС): по нему ищет «Просмотреть»
);

-- Один заказ = один номер; повторное сохранение дополняет его коды.
CREATE UNIQUE INDEX cz2_orders_name_uniq ON cz2_orders (order_name);

CREATE TABLE cz2_codes (
    id           BIGSERIAL PRIMARY KEY,
    order_id     BIGINT NOT NULL REFERENCES cz2_orders(id) ON DELETE CASCADE,
    product_id   TEXT NOT NULL,  -- uuid товара МС
    product_name TEXT NOT NULL,  -- подпись под кодом при печати
    code         TEXT NOT NULL   -- строка КМ как отсканирована (без AIM-префикса и ведущего GS)
);

CREATE INDEX cz2_codes_order_idx ON cz2_codes (order_id);

-- Повторный скан того же кода в том же заказе не плодит дубль.
CREATE UNIQUE INDEX cz2_codes_order_code_uniq ON cz2_codes (order_id, code);
