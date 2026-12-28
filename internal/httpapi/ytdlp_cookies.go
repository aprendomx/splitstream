package httpapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/aprendomx/splitstream/internal/pull"
	"github.com/aprendomx/splitstream/internal/store"
)

// De dónde salen las cookies con que yt-dlp consulta YouTube.
const (
	cookiesNinguna = "none"  // sin cookies
	cookiesPanel   = "panel" // subidas desde el panel, cifradas en la base
	cookiesEnv     = "env"   // SPLITSTREAM_YTDLP_COOKIES; manda sobre el panel
)

// ytdlpCookiesDTO es la respuesta de /api/url-source/cookies. Nunca lleva las cookies.
type ytdlpCookiesDTO struct {
	// Source es none, panel o env.
	Source string `json:"source"`
	// EnvPath es la ruta de SPLITSTREAM_YTDLP_COOKIES cuando Source es env.
	EnvPath string `json:"env_path"`
	// Cookies y YouTubeCookies cuentan las líneas del archivo subido: todas y las de
	// youtube.com. UploadedAt es cuándo se subió. Solo con Source panel.
	Cookies        int        `json:"cookies"`
	YouTubeCookies int        `json:"youtube_cookies"`
	UploadedAt     *time.Time `json:"uploaded_at"`
	// Rejected: YouTube rechazó estas cookies (contestó «no eres un bot» con ellas y sí
	// respondió sin ellas), así que se consulta sin cookies hasta que se cambien.
	Rejected bool `json:"rejected"`
}

// cookiesYouTube resume el estado de las cookies. Un fallo al leer la base se registra y
// cuenta como «sin cookies del panel»: no debe tumbar la tarjeta de la fuente por URL.
func (s *Server) cookiesYouTube(ctx context.Context) ytdlpCookiesDTO {
	dto := s.estadoCookies(ctx)
	if dto.Source != cookiesNinguna && s.rechazadas != nil {
		dto.Rejected = s.rechazadas(ctx)
	}
	return dto
}

func (s *Server) estadoCookies(ctx context.Context) ytdlpCookiesDTO {
	if s.cookiesEnv != "" {
		return ytdlpCookiesDTO{Source: cookiesEnv, EnvPath: s.cookiesEnv}
	}
	info, err := s.db.YtDlpCookiesInfo(ctx)
	if err != nil {
		s.logger.Error("no se pudo leer el estado de las cookies de YouTube", "err", err)
	}
	if info == nil {
		return ytdlpCookiesDTO{Source: cookiesNinguna}
	}
	en := info.UploadedAt
	return ytdlpCookiesDTO{Source: cookiesPanel, Cookies: info.Total, YouTubeCookies: info.YouTube, UploadedAt: &en}
}

func (s *Server) handleGetYtDlpCookies(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.cookiesYouTube(r.Context()))
}

// rechazarSiHayVariable responde 409 cuando las cookies vienen de la variable de entorno:
// subirlas o borrarlas desde el panel no cambiaría nada.
func (s *Server) rechazarSiHayVariable(w http.ResponseWriter) bool {
	if s.cookiesEnv == "" {
		return false
	}
	writeError(w, http.StatusConflict, codeConflict,
		"las cookies salen de SPLITSTREAM_YTDLP_COOKIES; quita la variable para gestionarlas desde el panel")
	return true
}

// handlePutYtDlpCookies recibe el archivo en el campo «file», lo valida y lo guarda cifrado.
func (s *Server) handlePutYtDlpCookies(w http.ResponseWriter, r *http.Request) {
	if s.rechazarSiHayVariable(w) {
		return
	}
	// El límite va antes de leer nada; el margen es para las cabeceras del multipart.
	r.Body = http.MaxBytesReader(w, r.Body, pull.MaxCookiesBytes+64<<10)
	archivo, _, err := r.FormFile("file")
	if err != nil {
		var tamano *http.MaxBytesError
		if errors.As(err, &tamano) {
			writeError(w, http.StatusRequestEntityTooLarge, codeInvalidInput, "el archivo de cookies pesa más de 1 MB")
			return
		}
		writeError(w, http.StatusBadRequest, codeInvalidInput, "no llegó ningún archivo en el campo «file»")
		return
	}
	defer archivo.Close()
	datos, err := io.ReadAll(io.LimitReader(archivo, pull.MaxCookiesBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, codeInvalidInput, "no se pudo leer el archivo de cookies")
		return
	}
	if len(datos) > pull.MaxCookiesBytes {
		writeError(w, http.StatusRequestEntityTooLarge, codeInvalidInput, "el archivo de cookies pesa más de 1 MB")
		return
	}

	info, err := pull.ValidarCookies(datos)
	if err != nil {
		// Los mensajes no citan el contenido: son cookies, aunque vengan mal.
		switch {
		case errors.Is(err, pull.ErrCookiesVacio):
			writeError(w, http.StatusBadRequest, codeInvalidInput, "el archivo de cookies está vacío")
		case errors.Is(err, pull.ErrCookiesSinYouTube):
			writeError(w, http.StatusBadRequest, codeInvalidInput,
				"el archivo no trae cookies de youtube.com: expórtalo con la sesión de YouTube abierta")
		default:
			writeError(w, http.StatusBadRequest, codeInvalidInput,
				"el archivo no está en formato Netscape (el de cookies.txt que lee yt-dlp)")
		}
		return
	}

	if _, err := s.db.SetYtDlpCookies(r.Context(), s.cipher, datos, info.Total, info.YouTube); err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.eventoCookies(r.Context(), "youtube_cookies_uploaded", "se subieron cookies de YouTube para yt-dlp")
	if s.onCookies != nil {
		s.onCookies()
	}
	writeJSON(w, http.StatusOK, s.cookiesYouTube(r.Context()))
}

func (s *Server) handleDeleteYtDlpCookies(w http.ResponseWriter, r *http.Request) {
	if s.rechazarSiHayVariable(w) {
		return
	}
	if err := s.db.DeleteYtDlpCookies(r.Context()); err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.eventoCookies(r.Context(), "youtube_cookies_deleted", "se borraron las cookies de YouTube")
	if s.onCookies != nil {
		s.onCookies()
	}
	writeJSON(w, http.StatusOK, s.cookiesYouTube(r.Context()))
}

// eventoCookies deja constancia en el registro: son credenciales de una cuenta, y si
// alguien entra en el panel y las cambia, se tiene que ver.
func (s *Server) eventoCookies(ctx context.Context, kind, msg string) {
	if _, err := s.db.LogEvent(ctx, store.Event{Level: store.LevelWarn, Kind: kind, Message: msg}); err != nil {
		s.logger.Error("no se pudo registrar el cambio de cookies", "kind", kind, "err", err)
	}
}
