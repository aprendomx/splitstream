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
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error"}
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
		args = append(args, "-c:a", "copy")
	} else {
		args = append(args, "-c", "copy")
	}
	return append(args, "-f", "flv", "pipe:1")
}

// encodeArgs son las opciones de la recodificación del video.
func (f FFmpeg) encodeArgs(e Encode) []string {
	enc := f.Encoder
	if enc == "" {
		enc = DefaultEncoder()
	}
	k := e.KeyframeSeconds
	if k <= 0 {
		k = 2
	}
	kbps := fmt.Sprintf("%dk", e.Kbps)
	var out []string
	if e.MaxHeight > 0 {
		// Solo reduce: lo que ya es más chico se queda como está. -2 mantiene la
		// proporción con un ancho par, que es lo que pide H.264 en 4:2:0.
		out = append(out, "-vf", fmt.Sprintf("scale=-2:'min(ih,%d)'", e.MaxHeight))
	}
	out = append(out,
		"-c:v", enc,
		"-b:v", kbps, "-maxrate", kbps, "-bufsize", fmt.Sprintf("%dk", e.Kbps*2),
		// Fotogramas clave por tiempo, no por número de cuadros: la fuente puede ir a
		// 30 o a 60 fps, y cambiar a mitad si entra un respaldo. -g es el tope por si el
		// codificador ignora la orden forzada; 60 cuadros por segundo es el peor caso.
		"-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%d)", k),
		"-g", fmt.Sprint(60*k),
		"-pix_fmt", "yuv420p", "-profile:v", "high")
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
