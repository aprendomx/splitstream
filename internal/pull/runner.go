package pull

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
)

// Runner abre un flujo de media y lo entrega como FLV. Es una interfaz para que el
// supervisor se pruebe sin ffmpeg.
type Runner interface {
	// Open arranca la lectura descrita por spec. El ReadCloser entrega FLV; wait espera
	// a que el proceso termine y devuelve por qué. Cancelar ctx lo mata.
	Open(ctx context.Context, spec OpenSpec) (stream io.ReadCloser, wait func() error, err error)
}

// OpenSpec es lo que hay que abrir y cómo.
type OpenSpec struct {
	// Media es la URL del video (o del video y el audio juntos).
	Media string
	// Audio, si no está vacío, es un segundo manifiesto con el audio (directos con video
	// y audio separados).
	Audio string
	// Encode, si no es nil, recodifica el video en vez de copiarlo.
	Encode *Encode
	// Reel indica que Media es la ruta de un archivo local (un reel de espera) y no una
	// URL: se reproduce a tamaño completo sobre un fondo desenfocado, en el mismo formato
	// que el directo. Exige Encode con Fixed.
	Reel bool
	// ReelSilent indica que el archivo del reel no trae audio: se genera silencio para
	// que el audio no se corte.
	ReelSilent bool
	// OnAudioLevel, si no es nil, mide el nivel RMS del audio con una segunda salida de
	// ffmpeg (a null) y llama a esta función con cada medición, desde la goroutine que
	// lee el stderr. nil = sin medición.
	OnAudioLevel func(AudioLevel)
}

// Encode es la recodificación del video.
//
// Copiar sin recodificar es lo más barato, pero hereda lo que traiga la fuente: el
// directo de Gobierno de México trae un fotograma clave cada 5 s, y YouTube avisa de que
// con más de 4 puede haber búfer; y cada fuente de respaldo llega con su propia
// resolución y su propio bitrate. Recodificar hace lo que hacía OBS: fotogramas clave
// fijos, bitrate constante y la misma resolución venga de donde venga.
type Encode struct {
	// Kbps es el bitrate de video, constante.
	Kbps int
	// KeyframeSeconds es la distancia entre fotogramas clave.
	KeyframeSeconds int
	// MaxHeight reescala lo que pase de esa altura (0 = no reescalar).
	MaxHeight int
	// Fixed fija un formato de salida común: 16:9 a MaxHeight (con bandas si hace falta),
	// 30 fps, colores bt709 y audio AAC 48 kHz estéreo. Lo usan las sesiones con reels:
	// el reel y el directo salen por la misma conexión RTMP, así que tienen que compartir
	// los sequence headers de video y de audio.
	Fixed bool
}

// FixedSize devuelve el tamaño de salida del formato fijo: 16:9 con ancho y alto pares.
// 0 equivale a 1080.
func FixedSize(maxHeight int) (w, h int) {
	if maxHeight <= 0 {
		maxHeight = 1080
	}
	h = maxHeight &^ 1
	w = (h*16/9 + 1) &^ 1
	return w, h
}

// fixedLevel es el nivel H.264 del formato fijo según la altura de salida.
func fixedLevel(h int) string {
	switch {
	case h <= 1080:
		return "4.1"
	case h <= 1440:
		return "5.0"
	default:
		return "5.1"
	}
}

// HasAudio dice si el archivo trae al menos una pista de audio. Cualquier fallo (el
// archivo no existe, no es media) cuenta como que no.
func (f FFmpeg) HasAudio(ctx context.Context, path string) bool {
	bin := f.Path
	if bin == "" {
		bin = "ffmpeg"
	}
	// Sin salida ffmpeg termina con error, pero antes imprime las pistas en stderr.
	out, _ := exec.CommandContext(ctx, bin, "-hide_banner", "-i", path).CombinedOutput() //nolint:gosec // G204: ver Open
	return strings.Contains(string(out), "Audio:")
}

// FFmpeg es el Runner de verdad: copia el flujo a FLV sin recodificar, igual que OBS con
// la salida en «copiar». La CPU que gasta es despreciable.
type FFmpeg struct {
	Path string // vacío = "ffmpeg"
	// Encoder es el codificador H.264 para la recodificación. Vacío = DefaultEncoder.
	Encoder string
}

// DefaultEncoder es el codificador H.264 que se usa si no se configura otro: libx264 en
// todas las plataformas, también en macOS.
//
// VideoToolbox (el de hardware de macOS) apenas gasta CPU, pero no rellena: con una imagen
// quieta entrega lo que necesita y no el bitrate pedido (34 kbps de 6800 en las pruebas,
// también con -constant_bit_rate). YouTube lo ve y avisa de que el bitrate está por
// debajo del recomendado. libx264 con -nal-hrd cbr sí lo mantiene, y en un Mac con Apple
// Silicon codifica 1080p30 a unas 18 veces el tiempo real. Quien prefiera el de hardware
// lo elige con SPLITSTREAM_FFMPEG_ENCODER=h264_videotoolbox.
func DefaultEncoder() string { return "libx264" }

// Open implementa Runner.
func (f FFmpeg) Open(ctx context.Context, spec OpenSpec) (io.ReadCloser, func() error, error) {
	path := f.Path
	if path == "" {
		path = "ffmpeg"
	}
	args := f.args(spec)
	// La ruta viene de la configuración del operador y la URL va como valor de -i.
	cmd := exec.CommandContext(ctx, path, args...) //nolint:gosec // G204: ver arriba
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	stderr := &tailBuffer{max: 2048}
	cmd.Stderr = stderr
	if spec.OnAudioLevel != nil {
		cmd.Stderr = &levelParser{on: spec.OnAudioLevel, tail: stderr}
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("no se pudo arrancar ffmpeg: %w", err)
	}
	var (
		once    sync.Once
		waitErr error
	)
	wait := func() error {
		once.Do(func() { waitErr = f.wait(ctx, cmd, stderr) })
		return waitErr
	}
	return stdout, wait, nil
}

// wait recoge el proceso y explica su salida con el final de su stderr.
func (f FFmpeg) wait(ctx context.Context, cmd *exec.Cmd, stderr *tailBuffer) error {
	err := cmd.Wait()
	if err != nil && ctx.Err() == nil {
		if t := strings.TrimSpace(stderr.String()); t != "" {
			return fmt.Errorf("ffmpeg: %s", ultimaLinea(t))
		}
		return fmt.Errorf("ffmpeg: %w", err)
	}
	return nil
}

// args arma la línea de órdenes de ffmpeg. Está aparte para poder probarla.
func (f FFmpeg) args(spec OpenSpec) []string {
	args := f.mainArgs(spec)
	if spec.OnAudioLevel == nil {
		return args
	}
	// ametadata=print sin file= escribe en el log a nivel info, y -nostats evita que el
	// progreso de ffmpeg se mezcle con él.
	args = append([]string{"-hide_banner", "-nostdin", "-nostats", "-loglevel", "info"}, args[4:]...)
	audio := "0:a:0"
	if spec.ReelSilent || (!spec.Reel && spec.Audio != "") {
		audio = "1:a:0"
	}
	return append(args, audioLevelOutput(audio)...)
}

// mainArgs arma la salida principal (FLV a stdout) sin medición.
func (f FFmpeg) mainArgs(spec OpenSpec) []string {
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error"}
	if spec.Reel {
		return f.reelArgs(spec, args)
	}
	if spec.Audio != "" {
		// Con dos entradas, -copyts es lo que las mantiene sincronizadas. Sin él, ffmpeg
		// arranca cada entrada en cero por separado, y basta con que el manifiesto de
		// audio empiece un segmento después que el de video —lo normal en un directo—
		// para que el audio quede adelantado ese segmento entero (2 s en las pruebas).
		// Con -copyts se conservan los tiempos originales, que en los dos manifiestos
		// salen del mismo reloj. Que no empiecen en cero no importa: timeline.go los
		// rebasa.
		args = append(args, "-copyts")
	}
	args = append(args, entrada(spec.Media)...)
	if spec.Audio != "" {
		args = append(args, entrada(spec.Audio)...)
		args = append(args, "-map", "0:v:0", "-map", "1:a:0")
	} else {
		args = append(args, "-map", "0:v:0", "-map", "0:a:0?")
	}
	if e := spec.Encode; e != nil {
		args = append(args, f.encodeArgs(*e)...)
		if e.Fixed {
			args = append(args, fixedAudio...)
		} else {
			args = append(args, "-c:a", "copy")
		}
	} else {
		args = append(args, "-c", "copy")
	}
	return append(args, "-f", "flv", "pipe:1")
}

// fixedAudio es el audio del formato fijo: el mismo AAC para el directo y para los reels.
var fixedAudio = []string{"-c:a", "aac", "-b:a", "160k", "-ar", "48000", "-ac", "2"}

// reelArgs arma la línea de un reel: archivo local, video sobre fondo desenfocado y
// audio del archivo o silencio. No lleva -rw_timeout, -copyts ni -re: es un archivo, y
// el pacer ya lo entrega en tiempo real.
func (f FFmpeg) reelArgs(spec OpenSpec, args []string) []string {
	e := Encode{Kbps: 6800, KeyframeSeconds: 2, Fixed: true}
	if spec.Encode != nil {
		e = *spec.Encode
	}
	e.Fixed = true
	w, h := FixedSize(e.MaxHeight)
	args = append(args, "-i", spec.Media)
	audio := "0:a:0"
	if spec.ReelSilent {
		args = append(args, "-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo")
		audio = "1:a:0"
	}
	// El fondo es el mismo video llenando el cuadro y desenfocado; encima, el video
	// completo centrado. Las conversiones a bt709 van en los dos scale.
	color := ":out_color_matrix=bt709:out_range=tv"
	graph := fmt.Sprintf("[0:v]split=2[bg][fg];"+
		"[bg]scale=%d:%d:force_original_aspect_ratio=increase%s,crop=%d:%d,boxblur=20:5[fondo];"+
		"[fg]scale=%d:%d:force_original_aspect_ratio=decrease%s[frente];"+
		"[fondo][frente]overlay=(W-w)/2:(H-h)/2,fps=30,setsar=1,format=yuv420p[v]",
		w, h, color, w, h, w, h, color)
	args = append(args, "-filter_complex", graph, "-map", "[v]", "-map", audio)
	args = append(args, f.codecArgs(e)...)
	args = append(args, fixedAudio...)
	if spec.ReelSilent {
		// anullsrc no termina: el reel acaba cuando acaba el video.
		args = append(args, "-shortest")
	}
	return append(args, "-f", "flv", "pipe:1")
}

// encodeArgs son las opciones de la recodificación del video, con su filtro.
func (f FFmpeg) encodeArgs(e Encode) []string {
	var out []string
	if e.Fixed {
		w, h := FixedSize(e.MaxHeight)
		out = append(out, "-vf", fmt.Sprintf(
			"scale=%d:%d:force_original_aspect_ratio=decrease:out_color_matrix=bt709:out_range=tv,"+
				"pad=%d:%d:(ow-iw)/2:(oh-ih)/2,fps=30,setsar=1,format=yuv420p", w, h, w, h))
	} else if e.MaxHeight > 0 {
		// Solo reduce: lo que ya es más chico se queda como está. -2 mantiene la
		// proporción con un ancho par, que es lo que pide H.264 en 4:2:0.
		out = append(out, "-vf", fmt.Sprintf("scale=-2:'min(ih,%d)'", e.MaxHeight))
	}
	return append(out, f.codecArgs(e)...)
}

// codecArgs son las opciones del codificador de video, sin filtro.
func (f FFmpeg) codecArgs(e Encode) []string {
	enc := f.Encoder
	if enc == "" {
		enc = DefaultEncoder()
	}
	k := e.KeyframeSeconds
	if k <= 0 {
		k = 2
	}
	kbps := fmt.Sprintf("%dk", e.Kbps)
	out := []string{
		"-c:v", enc,
		"-b:v", kbps, "-maxrate", kbps, "-bufsize", fmt.Sprintf("%dk", e.Kbps*2),
		// Fotogramas clave por tiempo, no por número de cuadros: la fuente puede ir a
		// 30 o a 60 fps, y cambiar a mitad si entra un respaldo. -g es el tope por si el
		// codificador ignora la orden forzada; 60 cuadros por segundo es el peor caso.
		"-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%d)", k),
		"-g", fmt.Sprint(60 * k),
		"-pix_fmt", "yuv420p", "-profile:v", "high"}
	if e.Fixed {
		// Las etiquetas de color y el nivel van fijos para que el SPS (VUI) sea idéntico
		// venga el video de donde venga.
		_, h := FixedSize(e.MaxHeight)
		out = append(out, "-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709",
			"-color_range", "tv", "-level:v", fixedLevel(h))
	}
	switch enc {
	case "libx264":
		// zerolatency quita los B-frames y el lookahead: sin ellos el codificador no
		// retiene segundos de video, que es lo que se quiere en una retransmisión.
		// sc_threshold 0 evita fotogramas clave extra en cada cambio de escena.
		// nal-hrd cbr rellena con datos de relleno cuando la imagen no necesita tantos
		// bits: el bitrate es constante de verdad y YouTube no avisa de que va bajo.
		out = append(out, "-preset", "veryfast", "-tune", "zerolatency", "-sc_threshold", "0",
			"-nal-hrd", "cbr")
	case "h264_videotoolbox":
		// realtime le pide al codificador de hardware que priorice ir a tiempo. Ojo: no
		// rellena, así que con imagen quieta el bitrate queda muy por debajo del pedido.
		out = append(out, "-realtime", "1", "-allow_sw", "1")
	}
	return out
}

// entrada arma las opciones de una entrada de ffmpeg. Van delante de su -i: así solo
// aplican a esa entrada.
func entrada(u string) []string {
	if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
		// rw_timeout está en microsegundos: si el servidor deja de mandar bytes, ffmpeg
		// se rinde solo en vez de quedarse colgado. El supervisor tiene además su propio
		// detector de congelamiento, que es el que manda.
		//
		// Sin -reconnect a propósito: con -reconnect_streamed, un servidor que no manda
		// Content-Length (pasa con CDNs y servidores caseros) hace que ffmpeg tome el fin
		// de cada segmento HLS por un corte y se quede reintentando, sin dar un frame. Se
		// vio probando el respaldo: el HLS que sin la opción se lee en 0,1 s no llegaba
		// nunca. Reconectar es trabajo del supervisor, que además sabe cambiar de fuente.
		return []string{"-rw_timeout", "15000000", "-i", u}
	}
	return []string{"-i", u}
}

// tailBuffer guarda solo los últimos max bytes de lo que se le escribe: el stderr de un
// ffmpeg de horas no debe crecer sin límite, y para explicar un fallo basta el final.
type tailBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf.Write(p)
	if over := t.buf.Len() - t.max; over > 0 {
		t.buf.Next(over)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.buf.String()
}
