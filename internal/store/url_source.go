package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// URLSource es una fuente de la lista de la fuente por URL.
type URLSource struct {
	Name string
	URL  string
}

// URLSourceSettings es la configuración de la fuente por URL: los ajustes y la lista, en
// orden de prioridad.
type URLSourceSettings struct {
	StallSeconds    int
	EndGraceSeconds int
	WaitMinutes     int
	PollSeconds     int
	ReturnToPrimary bool
	MaxHeight       int
	// Transcode recodifica el video en vez de copiarlo; VideoKbps es su bitrate (0 =
	// automático según MaxHeight) y KeyframeSeconds la distancia entre fotogramas clave.
	Transcode       bool
	VideoKbps       int
	KeyframeSeconds int
	// Reels de espera: mientras no hay audio en vivo se emite un reel. AudioThresholdDB es
	// el nivel bajo el cual hay silencio, AudioMinMS el audio sostenido que da por iniciado
	// el directo y AudioMaxWaitMinutes el tope de espera (0 = sin límite).
	ReelsEnabled        bool
	AudioThresholdDB    int
	AudioMinMS          int
	AudioMaxWaitMinutes int
	Sources             []URLSource
	UpdatedAt           time.Time
}

// AutoVideoKbps es el bitrate que se usa recodificando con VideoKbps en 0: el que YouTube
// recomienda para cada altura a 60 fps, que es como llegan los directos que más se
// retransmiten. Sobra un poco a 30 fps, que es mejor que quedarse corto.
func AutoVideoKbps(maxHeight int) int {
	switch {
	case maxHeight <= 480:
		return 2500
	case maxHeight <= 720:
		return 4500
	case maxHeight <= 1080:
		return 6800
	default:
		return 13000
	}
}

// Límites. Duplican los CHECK del esquema para que el error llegue antes y legible.
const (
	MaxURLSources   = 8
	maxURLSourceLen = 2048
	maxURLNameLen   = 80
)

// URLSourceSettings devuelve la configuración guardada.
func (d *DB) URLSourceSettings(ctx context.Context) (*URLSourceSettings, error) {
	var (
		s         URLSourceSettings
		retorno   int
		updatedAt string
	)
	err := d.ex.QueryRowContext(ctx,
		`SELECT stall_seconds, end_grace_seconds, wait_minutes, poll_seconds, return_to_primary, max_height, updated_at
		   FROM url_source_settings WHERE id = 1`).
		Scan(&s.StallSeconds, &s.EndGraceSeconds, &s.WaitMinutes, &s.PollSeconds, &retorno, &s.MaxHeight, &updatedAt)
	if err != nil {
		return nil, fmt.Errorf("leer la fuente por URL: %w", err)
	}
	s.ReturnToPrimary = retorno == 1
	if s.UpdatedAt, err = time.Parse(time.RFC3339Nano, updatedAt); err != nil {
		return nil, fmt.Errorf("updated_at inválido: %w", err)
	}
	var recodificar int
	if err := d.ex.QueryRowContext(ctx,
		`SELECT transcode, video_kbps, keyframe_seconds FROM url_source_video WHERE id = 1`).
		Scan(&recodificar, &s.VideoKbps, &s.KeyframeSeconds); err != nil {
		return nil, fmt.Errorf("leer el video de la fuente por URL: %w", err)
	}
	s.Transcode = recodificar == 1
	var reels int
	if err := d.ex.QueryRowContext(ctx,
		`SELECT enabled, threshold_db, min_ms, max_wait_minutes FROM url_source_reels WHERE id = 1`).
		Scan(&reels, &s.AudioThresholdDB, &s.AudioMinMS, &s.AudioMaxWaitMinutes); err != nil {
		return nil, fmt.Errorf("leer los reels de la fuente por URL: %w", err)
	}
	s.ReelsEnabled = reels == 1
	rows, err := d.ex.QueryContext(ctx, `SELECT name, url FROM url_sources ORDER BY position, id`)
	if err != nil {
		return nil, fmt.Errorf("leer las fuentes: %w", err)
	}
	defer rows.Close()
	s.Sources = []URLSource{}
	for rows.Next() {
		var src URLSource
		if err := rows.Scan(&src.Name, &src.URL); err != nil {
			return nil, fmt.Errorf("leer una fuente: %w", err)
		}
		s.Sources = append(s.Sources, src)
	}
	return &s, rows.Err()
}

// SaveURLSourceSettings reemplaza la configuración entera tras validarla: un valor
// inválido no modifica nada. Validar que cada URL tenga un esquema razonable le toca al
// llamante (internal/pull sabe qué abre ffmpeg); aquí solo se acota el tamaño.
func (d *DB) SaveURLSourceSettings(ctx context.Context, s URLSourceSettings) (*URLSourceSettings, error) {
	switch {
	case s.StallSeconds < 3 || s.StallSeconds > 300:
		return nil, invalidInput("el tiempo sin video antes de cambiar de fuente debe estar entre 3 y 300 segundos")
	case s.EndGraceSeconds < 10 || s.EndGraceSeconds > 86400:
		return nil, invalidInput("la espera antes de terminar debe estar entre 10 segundos y 24 horas")
	case s.WaitMinutes < 0 || s.WaitMinutes > 1440:
		return nil, invalidInput("la espera al iniciar debe estar entre 0 y 1440 minutos")
	case s.PollSeconds < 5 || s.PollSeconds > 600:
		return nil, invalidInput("el intervalo de consulta debe estar entre 5 y 600 segundos")
	case s.MaxHeight < 144 || s.MaxHeight > 4320:
		return nil, invalidInput("la resolución máxima debe estar entre 144 y 4320")
	case s.VideoKbps != 0 && (s.VideoKbps < 500 || s.VideoKbps > 51000):
		return nil, invalidInput("el bitrate de video debe estar entre 500 y 51000 kbps, o en 0 para automático")
	case s.KeyframeSeconds < 1 || s.KeyframeSeconds > 4:
		return nil, invalidInput("los fotogramas clave deben ir cada 1 a 4 segundos")
	case s.AudioThresholdDB < -90 || s.AudioThresholdDB > -10:
		return nil, invalidInput("el umbral de audio debe estar entre -90 y -10 dB")
	case s.AudioMinMS < 500 || s.AudioMinMS > 10000:
		return nil, invalidInput("el audio sostenido debe durar entre 500 y 10000 ms")
	case s.AudioMaxWaitMinutes < 0 || s.AudioMaxWaitMinutes > 60:
		return nil, invalidInput("la espera máxima del audio debe estar entre 0 y 60 minutos, o en 0 para no limitarla")
	case s.ReelsEnabled && s.WaitMinutes == 0:
		return nil, invalidInput("los reels de espera necesitan una espera al iniciar mayor que 0")
	case len(s.Sources) > MaxURLSources:
		return nil, invalidInput(fmt.Sprintf("caben como máximo %d fuentes", MaxURLSources))
	}
	limpias := make([]URLSource, 0, len(s.Sources))
	for _, src := range s.Sources {
		src.Name = strings.TrimSpace(src.Name)
		src.URL = strings.TrimSpace(src.URL)
		if src.URL == "" {
			return nil, invalidInput("cada fuente necesita una URL")
		}
		if len(src.URL) > maxURLSourceLen {
			return nil, invalidInput("la URL de la fuente es demasiado larga")
		}
		if len([]rune(src.Name)) > maxURLNameLen {
			return nil, invalidInput(fmt.Sprintf("el nombre de la fuente admite como máximo %d caracteres", maxURLNameLen))
		}
		limpias = append(limpias, src)
	}
	err := d.InTx(ctx, func(tx *DB) error {
		if _, err := tx.ex.ExecContext(ctx,
			`UPDATE url_source_settings SET stall_seconds = ?, end_grace_seconds = ?, wait_minutes = ?,
			        poll_seconds = ?, return_to_primary = ?, max_height = ?, updated_at = ? WHERE id = 1`,
			s.StallSeconds, s.EndGraceSeconds, s.WaitMinutes, s.PollSeconds,
			boolToInt(s.ReturnToPrimary), s.MaxHeight, nowRFC3339()); err != nil {
			return fmt.Errorf("guardar la fuente por URL: %w", err)
		}
		if _, err := tx.ex.ExecContext(ctx,
			`UPDATE url_source_video SET transcode = ?, video_kbps = ?, keyframe_seconds = ? WHERE id = 1`,
			boolToInt(s.Transcode), s.VideoKbps, s.KeyframeSeconds); err != nil {
			return fmt.Errorf("guardar el video de la fuente por URL: %w", err)
		}
		if _, err := tx.ex.ExecContext(ctx,
			`UPDATE url_source_reels SET enabled = ?, threshold_db = ?, min_ms = ?, max_wait_minutes = ? WHERE id = 1`,
			boolToInt(s.ReelsEnabled), s.AudioThresholdDB, s.AudioMinMS, s.AudioMaxWaitMinutes); err != nil {
			return fmt.Errorf("guardar los reels de la fuente por URL: %w", err)
		}
		if _, err := tx.ex.ExecContext(ctx, `DELETE FROM url_sources`); err != nil {
			return fmt.Errorf("guardar las fuentes: %w", err)
		}
		for i, src := range limpias {
			if _, err := tx.ex.ExecContext(ctx,
				`INSERT INTO url_sources (position, name, url) VALUES (?, ?, ?)`, i, src.Name, src.URL); err != nil {
				return fmt.Errorf("guardar las fuentes: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return d.URLSourceSettings(ctx)
}
