BEGIN;
CREATE TABLE countries (code TEXT PRIMARY KEY, name TEXT, note TEXT);
\copy countries (code, name, note) from 'data/countries.csv' with (format csv, header true)
COMMIT;
