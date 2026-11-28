CREATE TABLE audit_log (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    ts            INTEGER NOT NULL,
    actor_kind    TEXT    NOT NULL DEFAULT '',
    actor_name    TEXT    NOT NULL DEFAULT '',
    face          TEXT    NOT NULL DEFAULT '',
    action        TEXT    NOT NULL,
    resource_kind TEXT    NOT NULL,
    resource_name TEXT    NOT NULL DEFAULT '',
    summary_json  TEXT
);

CREATE INDEX audit_log_ts ON audit_log (ts);
CREATE INDEX audit_log_resource ON audit_log (resource_kind, resource_name);

CREATE TRIGGER audit_log_no_update
BEFORE UPDATE ON audit_log
BEGIN
    SELECT RAISE(ABORT, 'audit_log is append-only');
END;
