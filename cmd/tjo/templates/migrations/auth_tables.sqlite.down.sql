-- Drop child tables before users so foreign key checks succeed without CASCADE
-- (SQLite has no CASCADE clause on DROP TABLE).
DROP TABLE IF EXISTS remember_tokens;
DROP TABLE IF EXISTS tokens;
DROP TABLE IF EXISTS users;
