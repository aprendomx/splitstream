package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/aprendomx/splitstream/internal/crypto"
)

// YtDlpCookiesInfo describe las cookies guardadas sin descifrarlas: lo que enseña el panel.
type YtDlpCookiesInfo struct {
	Total      int
	YouTube    int
	UploadedAt time.Time
}

// SetYtDlpCookies guarda, cifradas, las cookies para yt-dlp. Sustituye las anteriores. La
// validación del formato es de quien llama (pull.ValidarCookies).
func (d *DB) SetYtDlpCookies(ctx context.Context, c *crypto.Cipher, datos []byte, total, youtube int) (*YtDlpCookiesInfo, error) {
	if len(datos) == 0 {
		return nil, invalidInput("el archivo de cookies llegó vacío")
	}
	cifrado, err := c.Encrypt(datos)
	if err != nil {
		return nil, fmt.Errorf("cifrar las cookies: %w", err)
	}
	ahora := time.Now()
	_, err = d.ex.ExecContext(ctx,
		`INSERT INTO ytdlp_cookies (id, data_encrypted, cookies_total, cookies_youtube, uploaded_at)
		 VALUES (1, ?, ?, ?, ?)
		 ON CONFLICT (id) DO UPDATE SET
		     data_encrypted = excluded.data_encrypted, cookies_total = excluded.cookies_total,
		     cookies_youtube = excluded.cookies_youtube, uploaded_at = excluded.uploaded_at`,
		cifrado, total, youtube, formatTime(ahora))
	if err != nil {
		return nil, fmt.Errorf("guardar las cookies: %w", err)
	}
	return &YtDlpCookiesInfo{Total: total, YouTube: youtube, UploadedAt: ahora.UTC()}, nil
}

// YtDlpCookiesInfo devuelve el resumen de las cookies guardadas, o nil si no hay.
func (d *DB) YtDlpCookiesInfo(ctx context.Context) (*YtDlpCookiesInfo, error) {
	var (
		info YtDlpCookiesInfo
		en   string
	)
	err := d.ex.QueryRowContext(ctx,
		`SELECT cookies_total, cookies_youtube, uploaded_at FROM ytdlp_cookies WHERE id = 1`).
		Scan(&info.Total, &info.YouTube, &en)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("leer las cookies: %w", err)
	}
	if info.UploadedAt, err = time.Parse(time.RFC3339Nano, en); err != nil {
		return nil, fmt.Errorf("uploaded_at inválido: %w", err)
	}
	return &info, nil
}

// YtDlpCookies descifra y devuelve las cookies guardadas, o nil si no hay.
func (d *DB) YtDlpCookies(ctx context.Context, c *crypto.Cipher) ([]byte, error) {
	var blob []byte
	err := d.ex.QueryRowContext(ctx, `SELECT data_encrypted FROM ytdlp_cookies WHERE id = 1`).Scan(&blob)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("leer las cookies: %w", err)
	}
	datos, err := c.Decrypt(blob)
	if err != nil {
		return nil, fmt.Errorf("descifrar las cookies: %w", err)
	}
	return datos, nil
}

// DeleteYtDlpCookies borra las cookies guardadas. Es idempotente.
func (d *DB) DeleteYtDlpCookies(ctx context.Context) error {
	if _, err := d.ex.ExecContext(ctx, `DELETE FROM ytdlp_cookies`); err != nil {
		return fmt.Errorf("borrar las cookies: %w", err)
	}
	return nil
}
