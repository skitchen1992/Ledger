-- +goose Up
-- Учётные записи Auth. username хранится нормализованным (без пробелов по краям,
-- в нижнем регистре): нормализацию выполняет сервис, UNIQUE решает гонку
-- одновременных регистраций. password_hash — хеш bcrypt, пароль не хранится.
CREATE TABLE users (
    id BIGSERIAL PRIMARY KEY,
    username TEXT NOT NULL UNIQUE CHECK (char_length(username) BETWEEN 3 AND 64),
    password_hash TEXT NOT NULL CHECK (password_hash <> ''),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- +goose Down
-- Удаляет таблицу вместе со всеми учётными записями.
DROP TABLE users;
