-- 000_roles.sql
-- Run once, as a database superuser, before the first migration:
--
--   psql -v db=workflow -v owner_password=... -v engine_password=... -f 000_roles.sql
--
-- Three roles, so the engine never connects as the owner of its own tables:
--
--   wf_owner    owns the tables and runs migrations. Used by the migration command only.
--   engine_app  a group that carries the privileges granted in 001_init.sql. Cannot log in.
--   wf_engine   what the running engine connects as. A member of engine_app.

CREATE ROLE wf_owner   LOGIN PASSWORD :'owner_password';
CREATE ROLE engine_app NOLOGIN;
CREATE ROLE wf_engine  LOGIN PASSWORD :'engine_password' IN ROLE engine_app;

CREATE DATABASE :"db" OWNER wf_owner;

REVOKE ALL     ON DATABASE :"db" FROM PUBLIC;
GRANT  CONNECT ON DATABASE :"db" TO engine_app;
