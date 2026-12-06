BEGIN;
CREATE TABLE countries (code TEXT PRIMARY KEY, name TEXT, note TEXT);
INSERT INTO countries (code, name, note) VALUES ('de', 'Germany', NULL);
INSERT INTO countries (code, name, note) VALUES ('fr', 'France', '');
COMMIT;
