package pull

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"
)

// MaxCookiesBytes acota el archivo de cookies que se acepta desde el panel. Uno exportado
// de un perfil dedicado a YouTube pesa unos pocos KB; 1 MiB da margen de sobra.
const MaxCookiesBytes = 1 << 20

// Errores de ValidarCookies. Son centinelas para que la API elija el mensaje sin
// analizar texto.
var (
	ErrCookiesVacio      = errors.New("el archivo de cookies está vacío")
	ErrCookiesFormato    = errors.New("el archivo no está en formato Netscape")
	ErrCookiesSinYouTube = errors.New("el archivo no trae cookies de YouTube")
)

// CookiesInfo resume un archivo de cookies válido.
type CookiesInfo struct {
	Total   int // líneas de cookie
	YouTube int // de ellas, las de youtube.com
}

// ValidarCookies comprueba que datos sea un archivo de cookies en formato Netscape, el que
// lee yt-dlp con --cookies, y que traiga cookies de YouTube. No mira si siguen vigentes:
// eso solo lo sabe YouTube.
func ValidarCookies(datos []byte) (CookiesInfo, error) {
	datos = bytes.TrimPrefix(datos, []byte("\xef\xbb\xbf")) // BOM de algunos editores
	if len(bytes.TrimSpace(datos)) == 0 {
		return CookiesInfo{}, ErrCookiesVacio
	}
	if !utf8.Valid(datos) || bytes.IndexByte(datos, 0) >= 0 {
		return CookiesInfo{}, ErrCookiesFormato
	}
	var info CookiesInfo
	for n, linea := range strings.Split(string(datos), "\n") {
		linea = strings.TrimRight(linea, "\r")
		if strings.TrimSpace(linea) == "" {
			continue
		}
		// #HttpOnly_ marca una cookie, no un comentario.
		if strings.HasPrefix(linea, "#") && !strings.HasPrefix(linea, "#HttpOnly_") {
			continue
		}
		campos := strings.Split(linea, "\t")
		if len(campos) != 7 {
			return CookiesInfo{}, fmt.Errorf("%w (línea %d)", ErrCookiesFormato, n+1)
		}
		info.Total++
		dominio := strings.ToLower(strings.TrimPrefix(campos[0], "#HttpOnly_"))
		if dominio == "youtube.com" || strings.HasSuffix(dominio, ".youtube.com") {
			info.YouTube++
		}
	}
	if info.Total == 0 {
		return CookiesInfo{}, ErrCookiesFormato
	}
	if info.YouTube == 0 {
		return CookiesInfo{}, ErrCookiesSinYouTube
	}
	return info, nil
}

// CookiesSource entrega el contenido del archivo de cookies para la próxima consulta, o
// nil si no hay. Se pide en cada consulta, para que subir o borrar las cookies desde el
// panel valga sin reiniciar.
type CookiesSource func(ctx context.Context) ([]byte, error)

// CookiesDeArchivo lee las cookies de una ruta fija (SPLITSTREAM_YTDLP_COOKIES).
func CookiesDeArchivo(ruta string) CookiesSource {
	return func(context.Context) ([]byte, error) {
		datos, err := os.ReadFile(ruta) //nolint:gosec // G304: ruta de la configuración del operador
		if err != nil {
			return nil, fmt.Errorf("no se pudo leer el archivo de cookies de yt-dlp: %w", err)
		}
		return datos, nil
	}
}

// escribirCookies deja las cookies en un archivo temporal que solo lee este usuario.
// yt-dlp reescribe al terminar el archivo que recibe: con varias consultas en paralelo se
// pisarían, y el original puede estar montado de solo lectura o no existir (el panel).
func escribirCookies(datos []byte) (string, error) {
	f, err := os.CreateTemp("", "splitstream-cookies-*.txt") // se crea con permisos 0600
	if err != nil {
		return "", fmt.Errorf("no se pudo preparar el archivo de cookies de yt-dlp: %w", err)
	}
	_, err = f.Write(datos)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", fmt.Errorf("no se pudo preparar el archivo de cookies de yt-dlp: %w", err)
	}
	return f.Name(), nil
}
