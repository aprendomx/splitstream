-- v1.4: cookies de YouTube subidas desde el panel para yt-dlp. Una sola fila, cifrada con
-- la master key como las demás credenciales. Los respaldos la dejan fuera (backup.go).
CREATE TABLE IF NOT EXISTS ytdlp_cookies (
    id              INTEGER PRIMARY KEY CHECK (id = 1),
    data_encrypted  BLOB    NOT NULL,
    cookies_total   INTEGER NOT NULL,
    cookies_youtube INTEGER NOT NULL,
    uploaded_at     TEXT    NOT NULL
);
