-- v1.2.2: recodificación del video de la fuente por URL. Copiar sin recodificar hereda lo
-- que traiga la fuente (el directo de Gobierno de México trae un fotograma clave cada 5 s;
-- YouTube pide 4 como máximo); recodificar deja fotogramas clave fijos y bitrate
-- constante, como OBS. Tabla aparte, sin ALTER TABLE: idempotente como las demás.
CREATE TABLE IF NOT EXISTS url_source_video (
    id               INTEGER PRIMARY KEY CHECK (id = 1),
    transcode        INTEGER NOT NULL DEFAULT 0 CHECK (transcode IN (0, 1)),
    -- 0 = automático según la resolución máxima.
    video_kbps       INTEGER NOT NULL DEFAULT 0 CHECK (video_kbps = 0 OR video_kbps BETWEEN 500 AND 51000),
    keyframe_seconds INTEGER NOT NULL DEFAULT 2 CHECK (keyframe_seconds BETWEEN 1 AND 4)
);
INSERT OR IGNORE INTO url_source_video (id) VALUES (1);
