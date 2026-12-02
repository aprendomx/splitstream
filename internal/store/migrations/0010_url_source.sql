-- v1.1: fuente por URL (internal/pull). Splitstream va a buscar el video a una URL —un
-- directo de YouTube, un HLS, un RTMP ajeno— en vez de esperar a OBS, con una lista de
-- respaldo en orden de prioridad. Sin ALTER TABLE: idempotente como las demás.
CREATE TABLE IF NOT EXISTS url_source_settings (
    id                INTEGER PRIMARY KEY CHECK (id = 1),
    stall_seconds     INTEGER NOT NULL DEFAULT 12  CHECK (stall_seconds BETWEEN 3 AND 300),
    end_grace_seconds INTEGER NOT NULL DEFAULT 180 CHECK (end_grace_seconds BETWEEN 10 AND 86400),
    wait_minutes      INTEGER NOT NULL DEFAULT 30  CHECK (wait_minutes BETWEEN 0 AND 1440),
    poll_seconds      INTEGER NOT NULL DEFAULT 30  CHECK (poll_seconds BETWEEN 5 AND 600),
    return_to_primary INTEGER NOT NULL DEFAULT 1   CHECK (return_to_primary IN (0, 1)),
    max_height        INTEGER NOT NULL DEFAULT 1080 CHECK (max_height BETWEEN 144 AND 4320),
    updated_at        TEXT    NOT NULL
);
INSERT OR IGNORE INTO url_source_settings (id, updated_at) VALUES (1, '1970-01-01T00:00:00.000000000Z');

-- Las fuentes, en orden de prioridad (position 0 = la principal).
CREATE TABLE IF NOT EXISTS url_sources (
    id       INTEGER PRIMARY KEY AUTOINCREMENT,
    position INTEGER NOT NULL,
    name     TEXT    NOT NULL DEFAULT '',
    url      TEXT    NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_url_sources_position ON url_sources (position);
