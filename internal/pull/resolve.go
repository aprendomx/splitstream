package pull

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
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
	// AudioURL, si no está vacío, es un segundo manifiesto con el audio: YouTube sirve
	// muchos directos con video y audio en HLS separados, sin ningún formato que los
	// traiga juntos, y entonces MediaURL solo tiene el video.
	AudioURL string
	// VideoID identifica la emisión concreta. Con él la sesión se queda con LA emisión
	// que estaba al aire: si el canal de respaldo empieza otro directo más tarde, no
	// cuenta como la misma (ver Supervisor).
	VideoID string
	Title   string
	// CookiesRechazadas dice que YouTube rechazó las cookies configuradas y que esta
	// respuesta se obtuvo sin ellas.
	CookiesRechazadas bool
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
	// Cookies entrega un archivo de cookies en formato Netscape, exportado por el
	// operador para que yt-dlp consulte con su cuenta. nil, o sin datos = sin cuenta.
	Cookies CookiesSource

	mu      sync.Mutex
	rechazo *[sha256.Size]byte // huella de las cookies que YouTube rechazó; nil = ninguna
}

// Resolve implementa Resolver.
//
// Si YouTube contesta con el bloqueo a una consulta hecha con cookies, se repite una vez
// sin ellas: unas cookies caducadas o rotadas provocan justo esa respuesta, aunque la IP
// esté limpia. Si sin cookies sí responde, esas cookies quedan marcadas como rechazadas y
// las consultas siguientes ya no las usan hasta que cambien (ver CookiesRechazadas).
func (y *YtDlp) Resolve(ctx context.Context, rawURL, pinned string, maxHeight int) (Resolved, error) {
	if esDirecta(rawURL) {
		// No hay forma barata de saber si un HLS o un RTMP ajeno está vivo sin abrirlo:
		// se da por vivo y es ffmpeg quien lo desmiente. El VideoID es la URL misma.
		return Resolved{Status: StatusLive, MediaURL: rawURL, VideoID: rawURL}, nil
	}
	var datos []byte
	if y.Cookies != nil {
		var err error
		if datos, err = y.Cookies(ctx); err != nil {
			return Resolved{Status: StatusError}, err
		}
	}
	if len(datos) == 0 {
		return y.consultar(ctx, rawURL, pinned, maxHeight, nil)
	}
	huella := sha256.Sum256(datos)
	if y.rechazadas(huella) {
		res, err := y.consultar(ctx, rawURL, pinned, maxHeight, nil)
		res.CookiesRechazadas = true
		return res, err
	}
	res, err := y.consultar(ctx, rawURL, pinned, maxHeight, datos)
	if !errors.Is(err, ErrBlocked) || ctx.Err() != nil {
		return res, err
	}
	res2, err2 := y.consultar(ctx, rawURL, pinned, maxHeight, nil)
	if errors.Is(err2, ErrBlocked) {
		// Tampoco sin cookies: es la IP, no las cookies.
		return res, err
	}
	y.marcarRechazadas(huella)
	res2.CookiesRechazadas = true
	return res2, err2
}

// CookiesRechazadas dice si YouTube rechazó las últimas cookies con las que se intentó
// consultar. Se olvida en cuanto las cookies cambian.
func (y *YtDlp) CookiesRechazadas(ctx context.Context) bool {
	if y.Cookies == nil {
		return false
	}
	datos, err := y.Cookies(ctx)
	if err != nil || len(datos) == 0 {
		return false
	}
	return y.rechazadas(sha256.Sum256(datos))
}

func (y *YtDlp) rechazadas(h [sha256.Size]byte) bool {
	y.mu.Lock()
	defer y.mu.Unlock()
	return y.rechazo != nil && *y.rechazo == h
}

func (y *YtDlp) marcarRechazadas(h [sha256.Size]byte) {
	y.mu.Lock()
	defer y.mu.Unlock()
	y.rechazo = &h
}

// consultar corre yt-dlp una vez, con las cookies dadas o sin ninguna (nil).
func (y *YtDlp) consultar(ctx context.Context, rawURL, pinned string, maxHeight int, cookies []byte) (Resolved, error) {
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
	// El video tiene que ser H.264: es lo único que llega a las plataformas sin
	// recodificar. Primero se pide video y audio por separado, en HLS: muchos directos
	// de YouTube ya solo se sirven así (formatos «video only» y «audio only», ninguno
	// combinado), y ffmpeg los junta (runner.go). Si el directo sí trae un formato
	// combinado, cualquiera de las alternativas siguientes lo toma.
	formato := fmt.Sprintf(
		"bv*[vcodec^=avc1][height<=%[1]d][protocol*=m3u8]+ba[protocol*=m3u8]"+
			"/b[vcodec^=avc1][acodec!=none][height<=%[1]d][protocol*=m3u8]"+
			"/bv*[vcodec^=avc1][height<=%[1]d]+ba"+
			"/b[vcodec^=avc1][acodec!=none][height<=%[1]d]"+
			"/b[height<=%[1]d]/b",
		h)
	path := y.Path
	if path == "" {
		path = "yt-dlp"
	}
	// La ruta viene de la configuración del operador y la URL pasó ValidateURL (esquema
	// obligatorio); el «--» impide además que se lea como opción.
	args := []string{"--no-warnings", "--no-playlist", "--ignore-config", "--no-progress"}
	if len(cookies) > 0 {
		copia, err := escribirCookies(cookies)
		if err != nil {
			return Resolved{Status: StatusError}, err
		}
		defer func() { _ = os.Remove(copia) }()
		args = append(args, "--cookies", copia)
	}
	args = append(args,
		"-f", formato,
		// Dos líneas de metadatos y después una URL por formato elegido: una si es
		// combinado, dos (video y audio, en ese orden) si van separados.
		"--print", "%(id)s\t%(live_status)s\t%(title)s",
		"--print", "%(urls)s",
		"--", target)
	cmd := exec.CommandContext(ctx, path, args...) //nolint:gosec // G204: ver arriba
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
		if esYouTube(rawURL) && esBloqueo(msg) {
			return Resolved{Status: StatusError}, ErrBlocked
		}
		return Resolved{Status: StatusError}, fmt.Errorf("yt-dlp: %s", ultimaLinea(errOut.String()))
	}
	return parseYtDlp(out.String(), pinned)
}

// parseYtDlp interpreta lo que escriben los dos --print: una línea «id, estado,
// título» separada por tabuladores y, debajo, una URL por formato elegido.
func parseYtDlp(salida, pinned string) (Resolved, error) {
	var lineas []string
	for _, l := range strings.Split(strings.ReplaceAll(salida, "\r\n", "\n"), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lineas = append(lineas, l)
		}
	}
	meta := -1
	for i, l := range lineas {
		if strings.Count(l, "\t") >= 2 {
			meta = i
			break
		}
	}
	if meta < 0 {
		return Resolved{Status: StatusError}, fmt.Errorf("yt-dlp devolvió algo inesperado")
	}
	partes := strings.SplitN(lineas[meta], "\t", 3)
	r := Resolved{VideoID: partes[0], Title: partes[2]}
	var urls []string
	for _, l := range lineas[meta+1:] {
		if strings.Contains(l, "://") {
			urls = append(urls, l)
		}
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
		return r, nil
	}
	switch len(urls) {
	case 1:
		r.MediaURL = urls[0]
	case 2:
		r.MediaURL, r.AudioURL = urls[0], urls[1]
	default:
		return Resolved{Status: StatusError}, fmt.Errorf("yt-dlp no devolvió las URLs del directo")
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
