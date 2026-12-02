package pull

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"strings"
	"time"
)

// LiveStatus es lo que se sabe de una fuente al consultarla.
type LiveStatus string

const (
	StatusUnknown LiveStatus = "unknown" // todavía no se consultó
	StatusLive    LiveStatus = "live"    // en vivo ahora
	StatusOffline LiveStatus = "offline" // no está en vivo (o todavía no empieza)
	StatusEnded   LiveStatus = "ended"   // la emisión que tenía fijada ya terminó
	StatusError   LiveStatus = "error"   // la consulta falló por otra razón
)

// Resolved es el resultado de consultar una fuente.
type Resolved struct {
	Status LiveStatus
	// MediaURL es lo que se le pasa a ffmpeg: el manifiesto HLS de YouTube, o la propia
	// URL si ya era un flujo directo.
	MediaURL string
	// VideoID identifica la emisión concreta. Con él la sesión se queda con LA emisión
	// que estaba al aire: si el canal de respaldo empieza otro directo más tarde, no
	// cuenta como la misma (ver Supervisor).
	VideoID string
	Title   string
}

// Resolver consulta una fuente. pinned, si no está vacío, es el VideoID que la sesión
// fijó para esta fuente: hay que preguntar por ESA emisión, no por lo que el canal tenga
// al aire ahora. maxHeight acota la resolución que se elige (0 = 1080).
type Resolver interface {
	Resolve(ctx context.Context, rawURL, pinned string, maxHeight int) (Resolved, error)
}

// esDirecta dice si la URL ya es un flujo que ffmpeg sabe abrir sin ayuda.
func esDirecta(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "rtmp", "rtmps", "srt", "rtsp", "udp", "tcp":
		return true
	case "http", "https":
		p := strings.ToLower(u.Path)
		return strings.HasSuffix(p, ".m3u8") || strings.HasSuffix(p, ".flv") || strings.HasSuffix(p, ".ts")
	}
	return false
}

// NeedsResolver dice si la URL necesita yt-dlp para convertirse en algo que ffmpeg abra.
func NeedsResolver(raw string) bool { return !esDirecta(strings.TrimSpace(raw)) }

// ValidateURL comprueba que una URL de fuente tenga sentido antes de guardarla.
func ValidateURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return errors.New("la URL de la fuente no es válida")
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "rtmp", "rtmps", "srt", "rtsp", "udp", "tcp":
		return nil
	}
	return errors.New("la URL de la fuente no es válida")
}

// YtDlp resuelve con yt-dlp todo lo que no sea un flujo directo: canales y videos de
// YouTube, y cualquier otro sitio que yt-dlp entienda.
type YtDlp struct {
	Path    string // ruta del ejecutable; vacío = "yt-dlp"
	Timeout time.Duration
}

// Resolve implementa Resolver.
func (y YtDlp) Resolve(ctx context.Context, rawURL, pinned string, maxHeight int) (Resolved, error) {
	if esDirecta(rawURL) {
		// No hay forma barata de saber si un HLS o un RTMP ajeno está vivo sin abrirlo:
		// se da por vivo y es ffmpeg quien lo desmiente. El VideoID es la URL misma.
		return Resolved{Status: StatusLive, MediaURL: rawURL, VideoID: rawURL}, nil
	}
	target := rawURL
	if pinned != "" && esYouTube(rawURL) {
		target = "https://www.youtube.com/watch?v=" + pinned
	}
	timeout := y.Timeout
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Retransmitir 1080p a tres destinos son ~13 Mbps de subida; con 720 cabe en casi
	// cualquier conexión. Por eso es ajustable.
	h := maxHeight
	if h <= 0 {
		h = 1080
	}
	// Se pide un formato con video H.264 y audio ya juntos: es lo único que llega a las
	// plataformas sin recodificar. Los directos de YouTube los sirven así por HLS.
	formato := fmt.Sprintf(
		"best[vcodec^=avc1][acodec!=none][height<=%[1]d][protocol*=m3u8]/best[vcodec^=avc1][acodec!=none][height<=%[1]d]/best[height<=%[1]d]/best",
		h)
	path := y.Path
	if path == "" {
		path = "yt-dlp"
	}
	// La ruta viene de la configuración del operador y la URL pasó ValidateURL (esquema
	// obligatorio); el «--» impide además que se lea como opción.
	cmd := exec.CommandContext(ctx, path, //nolint:gosec // G204: ver arriba
		"--no-warnings", "--no-playlist", "--ignore-config", "--no-progress",
		"-f", formato,
		"--print", "%(id)s\t%(live_status)s\t%(url)s\t%(title)s",
		"--", target)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	if ctx.Err() != nil {
		return Resolved{Status: StatusError}, fmt.Errorf("yt-dlp no respondió a tiempo")
	}
	if err != nil {
		msg := strings.ToLower(errOut.String())
		switch {
		case strings.Contains(msg, "not currently live"),
			strings.Contains(msg, "will begin"),
			strings.Contains(msg, "premieres in"),
			strings.Contains(msg, "this live event"),
			strings.Contains(msg, "is offline"):
			return Resolved{Status: StatusOffline}, nil
		}
		return Resolved{Status: StatusError}, fmt.Errorf("yt-dlp: %s", ultimaLinea(errOut.String()))
	}
	return parseYtDlp(out.String(), pinned)
}

// parseYtDlp interpreta la línea que --print escribe.
func parseYtDlp(salida, pinned string) (Resolved, error) {
	linea := ultimaLinea(salida)
	partes := strings.SplitN(linea, "\t", 4)
	if len(partes) < 3 {
		return Resolved{Status: StatusError}, fmt.Errorf("yt-dlp devolvió algo inesperado")
	}
	r := Resolved{VideoID: partes[0], MediaURL: partes[2]}
	if len(partes) == 4 {
		r.Title = partes[3]
	}
	switch partes[1] {
	case "is_live":
		r.Status = StatusLive
	case "was_live", "post_live":
		r.Status = StatusEnded
	case "is_upcoming":
		r.Status = StatusOffline
	default: // not_live, NA: un video normal, no un directo
		if pinned != "" {
			r.Status = StatusEnded
		} else {
			r.Status = StatusOffline
		}
	}
	if r.Status != StatusLive {
		r.MediaURL = ""
	}
	return r, nil
}

func esYouTube(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "youtu.be" || h == "youtube.com" || strings.HasSuffix(h, ".youtube.com")
}

func ultimaLinea(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}
