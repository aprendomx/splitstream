package pull

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/aprendomx/splitstream/internal/relay"
)

// reelExts son las extensiones que se aceptan como reel, sin importar mayúsculas.
var reelExts = []string{".mp4", ".mov", ".m4v", ".mkv", ".webm"}

// errNoReels indica que una vuelta entera de reels (o la carpeta vacía) no dio video.
var errNoReels = errors.New("ningún reel dio video")

// ListReels devuelve las rutas absolutas de los reels de dir, ordenadas por nombre. Se
// ignoran las subcarpetas y los archivos ocultos (con punto inicial).
func ListReels(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || strings.HasPrefix(name, ".") {
			continue
		}
		ext := strings.ToLower(filepath.Ext(name))
		for _, want := range reelExts {
			if ext == want {
				out = append(out, filepath.Join(abs, name))
				break
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// reelPlayer reproduce en bucle los reels de una carpeta como relleno mientras el
// directo no está al aire.
type reelPlayer struct {
	runner   Runner
	dir      string
	encode   Encode
	hasAudio func(path string) bool
	// emit entrega un mensaje; devuelve false si hay que parar.
	emit   func(ctx context.Context, m *relay.Message) bool
	events EventFunc
	// onReel recibe el nombre base de cada reel al empezarlo.
	onReel func(name string)
	// segment se llama una vez justo antes del primer mensaje de cada reel (abre un
	// segmento nuevo en la línea de tiempo).
	segment func()
}

// run reproduce los reels uno tras otro y vuelve a listar la carpeta en cada vuelta.
// Devuelve nil si ctx se cancela (o emit pide parar) y errNoReels si una vuelta entera
// no dio video.
func (p *reelPlayer) run(ctx context.Context) error {
	for {
		if ctx.Err() != nil {
			return nil
		}
		reels, err := ListReels(p.dir)
		if err != nil {
			p.events("warn", "url_source_reel_error", fmt.Sprintf("no se pudo leer la carpeta de reels: %v", err))
		}
		dioVideo := false
		for _, path := range reels {
			if ctx.Err() != nil {
				return nil
			}
			ok, parar := p.play(ctx, path)
			if ok {
				dioVideo = true
			}
			if parar {
				return nil
			}
		}
		if ctx.Err() != nil {
			return nil
		}
		if !dioVideo {
			p.events("error", "url_source_reels_failed", "ningún reel de espera dio video")
			return errNoReels
		}
	}
}

// play reproduce un reel hasta que acaba. dioVideo dice si salió algún frame de video
// (sin contar el sequence header) y parar si hay que detener todo el bucle.
func (p *reelPlayer) play(ctx context.Context, path string) (dioVideo, parar bool) {
	name := filepath.Base(path)
	p.onReel(name)
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	spec := OpenSpec{Media: path, Reel: true, ReelSilent: !p.hasAudio(path), Encode: &p.encode}
	stream, wait, err := p.runner.Open(runCtx, spec)
	if err != nil {
		if ctx.Err() != nil {
			return false, true
		}
		p.events("warn", "url_source_reel_error", fmt.Sprintf("%s: %v", name, err))
		return false, false
	}

	type item struct {
		msg *relay.Message
		err error
	}
	ch := make(chan item, 64)
	go func() {
		defer close(ch)
		d := newDemuxer(stream)
		for {
			m, err := d.next()
			select {
			case ch <- item{m, err}:
			case <-runCtx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	// Misma disciplina que Supervisor.play: matar ffmpeg, cerrar su salida para
	// desbloquear al lector y recoger el proceso para no dejar zombis.
	defer func() {
		cancel()
		_ = stream.Close()
		for range ch {
		}
		_ = wait()
	}()

	primero := true
	for {
		select {
		case <-ctx.Done():
			return dioVideo, true
		case it, ok := <-ch:
			if !ok { // el lector salió porque se canceló el contexto
				return dioVideo, true
			}
			if it.err != nil {
				if ctx.Err() != nil { // el error lo provocó la cancelación: no es un reel roto
					return dioVideo, true
				}
				if !dioVideo {
					motivo := "no dio video"
					if !errors.Is(it.err, io.EOF) {
						motivo = fmt.Sprintf("no dio video: %v", it.err)
					}
					p.events("warn", "url_source_reel_error", fmt.Sprintf("%s: %s", name, motivo))
				}
				return dioVideo, false
			}
			if primero {
				primero = false
				if p.segment != nil {
					p.segment()
				}
			}
			if !p.emit(ctx, it.msg) {
				return dioVideo, true
			}
			if it.msg.Kind == relay.KindVideo && !it.msg.IsSeqHeader {
				dioVideo = true
			}
		}
	}
}
