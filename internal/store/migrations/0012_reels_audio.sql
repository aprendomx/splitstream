-- v1.3: reels de espera y destinos que se conectan cuando llega el audio. Tablas aparte,
-- sin ALTER TABLE: idempotentes como las demás.
CREATE TABLE IF NOT EXISTS url_source_reels (
    id               INTEGER PRIMARY KEY CHECK (id = 1),
    enabled          INTEGER NOT NULL DEFAULT 0 CHECK (enabled IN (0, 1)),
    -- Nivel por debajo del cual el audio cuenta como silencio.
    threshold_db     INTEGER NOT NULL DEFAULT -50 CHECK (threshold_db BETWEEN -90 AND -10),
    -- Milisegundos de audio sostenido para darlo por iniciado.
    min_ms           INTEGER NOT NULL DEFAULT 2000 CHECK (min_ms BETWEEN 500 AND 10000),
    -- 0 = esperar el audio sin límite.
    max_wait_minutes INTEGER NOT NULL DEFAULT 5 CHECK (max_wait_minutes BETWEEN 0 AND 60)
);
INSERT OR IGNORE INTO url_source_reels (id) VALUES (1);

-- Sin fila, el destino se conecta al arrancar la sesión ('start').
CREATE TABLE IF NOT EXISTS destination_connect (
    destination_id INTEGER PRIMARY KEY REFERENCES destinations(id) ON DELETE CASCADE,
    connect_on     TEXT NOT NULL CHECK (connect_on IN ('start', 'audio'))
);
