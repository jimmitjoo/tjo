-- Drop child tables before users: MySQL and MariaDB ignore CASCADE on DROP
-- TABLE and refuse dropping a parent table still referenced by a foreign key.
DROP TABLE IF EXISTS remember_tokens;
DROP TABLE IF EXISTS tokens;
DROP TABLE IF EXISTS users;
