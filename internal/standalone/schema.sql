-- Пример базы самостоятельного сервера. Применяется при запуске (идемпотентно).
-- ЗАГЛУШКА: замените своими таблицами или миграциями.
CREATE TABLE IF NOT EXISTS departments (
    id    bigint PRIMARY KEY,
    name  text NOT NULL
);

CREATE TABLE IF NOT EXISTS employees (
    id             bigint PRIMARY KEY,
    full_name      text NOT NULL,
    position       text NOT NULL,
    phone          text,
    department_id  bigint REFERENCES departments(id),
    hired_on       date NOT NULL,
    updated_at     timestamptz NOT NULL DEFAULT now()
);
