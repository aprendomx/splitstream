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
	// Open arranca la lectura de mediaURL y, si audioURL no está vacío, toma el audio de
	// ahí (directos con video y audio separados). El ReadCloser entrega FLV; wait espera
	// a que el proceso termine y devuelve por qué. Cancelar ctx lo mata.
	Open(ctx context.Context, mediaURL, audioURL string) (stream io.ReadCloser, wait func() error, err error)
}

// FFmpeg es el Runner de verdad: copia el flujo a FLV sin recodificar, igual que OBS con
// la salida en «copiar». La CPU que gasta es despreciable.
type FFmpeg struct {
	Path string // vacío = "ffmpeg"
}

// Open implementa Runner.
func (f FFmpeg) Open(ctx context.Context, mediaURL, audioURL string) (io.ReadCloser, func() error, error) {
	path := f.Path
	if path == "" {
		path = "ffmpeg"
	}
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error"}
	if audioURL != "" {
		// Con dos entradas, -copyts es lo que las mantiene sincronizadas. Sin él, ffmpeg
		// arranca cada entrada en cero por separado, y basta con que el manifiesto de
		// audio empiece un segmento después que el de video —lo normal en un directo—
		// para que el audio quede adelantado ese segmento entero (2 s en las pruebas).
		// Con -copyts se conservan los tiempos originales, que en los dos manifiestos
		// salen del mismo reloj. Que no empiecen en cero no importa: timeline.go los
		// rebasa.
		args = append(args, "-copyts")
	}
	args = append(args, entrada(mediaURL)...)
	if audioURL != "" {
		args = append(args, entrada(audioURL)...)
		args = append(args, "-map", "0:v:0", "-map", "1:a:0")
	} else {
		args = append(args, "-map", "0:v:0", "-map", "0:a:0?")
	}
	args = append(args, "-c", "copy", "-f", "flv", "pipe:1")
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
