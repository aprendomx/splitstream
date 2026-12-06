package pull

import (
	"context"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/aprendomx/splitstream/internal/relay"
)

// ReelsConfig activa los reels de espera: videos de una carpeta que salen en bucle desde
// que se inicia la sesión hasta que el directo tiene audio.
type ReelsConfig struct {
	Dir string
}

// AudioWait activa la medición del audio del directo: los destinos que conectan «al
// iniciar el audio» (y, con reels, el paso de los reels al directo) esperan a que el nivel
// supere ThresholdDB durante Min seguidos.
type AudioWait struct {
	ThresholdDB float64
	Min         time.Duration
	// MaxWait es cuánto se espera al audio con un directo abierto antes de pasar igual
	// (0 = sin límite). Cuenta solo el tiempo con fuente abierta y se reinicia al cambiar
	// de fuente.
	MaxWait time.Duration
	// RecordAtAudio hace que la grabación empiece con el audio y no con la sesión.
	RecordAtAudio bool
}

// Valores por defecto de la espera del audio cuando hay reels y no se dice otra cosa.
const (
	DefaultAudioThresholdDB = -50
	DefaultAudioMin         = 2 * time.Second
	// defaultKeyframeSeconds es la distancia entre keyframes del formato fijo si no se dice.
	defaultKeyframeSeconds = 2
)

// autoKbps es el bitrate de vídeo por defecto según la altura de salida, el mismo criterio
// que store.AutoVideoKbps (0 = 1080).
func autoKbps(h int) int {
	switch {
	case h <= 0:
		return 6800
	case h <= 480:
		return 2500
	case h <= 720:
		return 4500
	case h <= 1080:
		return 6800
	default:
		return 13000
	}
}

// colaSegura es la capacidad de la cola entre el lector de ffmpeg y el bucle de play: unos
// 3 s de media, que absorben las ráfagas de un HLS sin dejar crecer la memoria si la
// fuente va más rápida que el tiempo real.
const colaSegura = 256

// mensajesPorSegundo acota por arriba los mensajes por segundo de un directo recodificado
// en formato fijo (30 fps de vídeo y ~47 tramas AAC por segundo), con margen.
const mensajesPorSegundo = 200

// sesion es lo que dura toda la sesión en el motor y comparten los reels y el directo.
// Solo la toca la goroutine de Supervisor.run (la salida, además, el reproductor de reels
// mientras suena, ver salida).
type sesion struct {
	out   *salida
	audio *AudioWait // nil = no se mide el audio
	// audioHecho: el audio ya empezó (o venció MaxWait). No se vuelve a medir ni a los reels.
	audioHecho bool
	reels      *reelsActivos // nil = no suenan reels
	keep       time.Duration // lo que guarda el búfer del directo
}

// midiendo dice si al abrir un directo hay que medir su audio.
func (ses *sesion) midiendo() bool { return ses.audio != nil && !ses.audioHecho }

// finReels es el canal que se cierra cuando el reproductor termina (nil sin reels).
func (ses *sesion) finReels() <-chan struct{} {
	if ses.reels == nil {
		return nil
	}
	return ses.reels.done
}

// revisarReels suelta los reels si el reproductor terminó solo (ninguno dio video): desde
// ahí se sigue como sin reels, con la sesión abierta esperando el directo.
func (ses *sesion) revisarReels() {
	if ses.reels == nil {
		return
	}
	select {
	case <-ses.reels.done:
		ses.reels = nil
	default:
	}
}

// pararReels corta los reels y espera a que el reproductor haya soltado la salida.
func (ses *sesion) pararReels() {
	if ses.reels == nil {
		return
	}
	ses.reels.cancel()
	<-ses.reels.done
	ses.reels = nil
}

// reelsActivos es el reproductor de reels en marcha en su goroutine.
type reelsActivos struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// arrancarReels pone en marcha el reproductor. Mientras suena, es el único que usa la
// salida.
func (s *Supervisor) arrancarReels(ctx context.Context, ses *sesion) {
	hasAudio := s.deps.HasAudio
	if hasAudio == nil {
		hasAudio = func(string) bool { return true }
	}
	rctx, cancel := context.WithCancel(ctx)
	r := &reelsActivos{cancel: cancel, done: make(chan struct{})}
	p := &reelPlayer{
		runner:   s.deps.Runner,
		dir:      s.cfg.Reels.Dir,
		encode:   *s.cfg.Encode,
		hasAudio: hasAudio,
		events:   s.deps.Events,
		emit: func(ctx context.Context, m *relay.Message) bool {
			_, ok := ses.out.enviar(ctx, m, nil)
			return ok
		},
		onReel: func(name string) {
			s.mu.Lock()
			s.reel = name
			s.mu.Unlock()
		},
		segment: ses.out.segmento,
	}
	s.mu.Lock()
	s.reelsOn = true
	s.mu.Unlock()
	go func() {
		defer close(r.done)
		_ = p.run(rctx) // errNoReels ya dejó su evento; se sigue como sin reels
		s.mu.Lock()
		s.reelsOn = false
		s.reel = ""
		s.mu.Unlock()
	}()
	ses.reels = r
}

// esperaDirecto es la espera del audio de un directo abierto. Dura lo que esa apertura:
// otra fuente (o la misma reabierta) empieza de cero.
type esperaDirecto struct {
	gate    *audioGate
	niveles *colaNiveles
	// buf guarda el directo mientras suenan los reels; nil = el directo sale ya.
	buf *liveBuffer
	// Anclas para pasar el reloj de la medición al de los timestamps FLV de entrada: el
	// primer nivel medido y el primer frame de audio leído.
	primerPTS time.Duration
	hayPTS    bool
	primerFLV uint32
	hayFLV    bool
}

func (ses *sesion) nuevaEspera() *esperaDirecto {
	e := &esperaDirecto{
		gate:    newAudioGate(ses.audio.ThresholdDB, ses.audio.Min),
		niveles: newColaNiveles(),
	}
	if ses.reels != nil {
		e.buf = newLiveBuffer(ses.keep)
	}
	return e
}

// capacidadCola dimensiona la cola entre el lector de ffmpeg y el bucle de play. Tras el
// cambio, lo guardado sale a ritmo real mientras el directo sigue llegando, así que lo que
// sale va por detrás de lo que llega hasta lo que guarda el búfer. Si la cola no cupiera,
// el lector se bloquearía: frenaría a ffmpeg (que con un HLS en vivo puede quedarse sin
// segmentos) y dejaría de anotar llegadas, y el detector lo tomaría por un congelamiento.
func (ses *sesion) capacidadCola(e *esperaDirecto) int {
	if e == nil || e.buf == nil {
		return colaSegura
	}
	return colaSegura + int(ses.keep.Seconds()*mensajesPorSegundo)
}

// observar anota el primer timestamp de audio de la apertura (antes de timeline).
func (e *esperaDirecto) observar(m *relay.Message) {
	if !e.hayFLV && m.Kind == relay.KindAudio && !m.IsSeqHeader {
		e.primerFLV, e.hayFLV = m.Timestamp, true
	}
}

// alimentar pasa al detector los niveles pendientes. Devuelve el timestamp FLV de entrada
// del inicio del audio cuando se detecta.
func (e *esperaDirecto) alimentar() (ts uint32, ok bool) {
	for _, l := range e.niveles.tomar() {
		if !e.hayPTS {
			e.primerPTS, e.hayPTS = l.PTS, true
		}
		if onset, ok := e.gate.feed(l); ok {
			if !e.hayFLV { // sin audio leído aún: no hay ancla, se toma lo último
				return math.MaxUint32, true
			}
			return ptsToFLV(onset, e.primerPTS, e.primerFLV), true
		}
	}
	return 0, false
}

// alDirecto pasa al directo cuando empieza el audio (o vence la espera): corta los reels y
// espera a que suelten la salida, conecta los destinos que esperaban el audio y emite lo
// guardado desde el keyframe anterior a ts (timestamp de entrada) como un segmento nuevo.
// Los destinos se conectan antes de emitir lo guardado para que reciban el programa desde
// ese keyframe, no unos segundos después del primer sonido. Devuelve ok=false si ctx se
// cancela o llega un regreso por preempt mientras sale lo guardado.
func (s *Supervisor) alDirecto(ctx context.Context, ses *sesion, e *esperaDirecto, ts uint32, preempt <-chan candidate) (*candidate, bool) {
	e.niveles.cerrar()
	ses.audioHecho = true
	s.setAwaiting(false)
	if e.buf == nil { // sin reels el directo ya está saliendo
		s.deps.Engine.ReleaseAudio()
		return nil, true
	}
	ses.pararReels()
	s.mu.Lock()
	actual := s.current
	s.mu.Unlock()
	if actual >= 0 {
		s.deps.Events("info", "url_source_on_air", fmt.Sprintf("al aire: %s", s.label(actual)))
	}
	guardado := e.buf.from(ts)
	e.buf = nil
	s.deps.Engine.ReleaseAudio()
	return s.emitirGuardado(ctx, ses, guardado, preempt)
}

// emitirGuardado saca lo guardado del directo como un segmento nuevo de la línea de tiempo.
// Se llama al soltar los reels: el segmento se abre aunque no haya nada guardado, porque lo
// que llegue después ya es del directo.
func (s *Supervisor) emitirGuardado(ctx context.Context, ses *sesion, guardado []*relay.Message, preempt <-chan candidate) (*candidate, bool) {
	ses.out.segmento()
	alinearCabeceras(guardado)
	for _, m := range guardado {
		if c, ok := ses.out.enviar(ctx, m, preempt); !ok {
			return c, false
		}
	}
	return nil, true
}

// alinearCabeceras pone a los sequence headers el timestamp del primer frame que les
// sigue. Se guardaron con el que traían al abrir (0); si salieran así, timeline abriría el
// segmento en 0 y el primer frame, segundos después, saltaría ese tiempo hacia delante.
func alinearCabeceras(msgs []*relay.Message) {
	for _, m := range msgs {
		if m.IsSeqHeader {
			continue
		}
		for _, h := range msgs {
			if h.IsSeqHeader {
				h.Timestamp = m.Timestamp
			}
		}
		return
	}
}

// colaNiveles recibe las mediciones del audio desde la goroutine que lee el stderr de
// ffmpeg sin bloquearla nunca: si se bloqueara, ffmpeg se pararía al llenarse la tubería.
type colaNiveles struct {
	mu      sync.Mutex
	niveles []AudioLevel
	cerrada bool
	aviso   chan struct{} // capacidad 1: hay niveles pendientes
}

func newColaNiveles() *colaNiveles { return &colaNiveles{aviso: make(chan struct{}, 1)} }

func (c *colaNiveles) poner(l AudioLevel) {
	c.mu.Lock()
	if c.cerrada {
		c.mu.Unlock()
		return
	}
	c.niveles = append(c.niveles, l)
	c.mu.Unlock()
	select {
	case c.aviso <- struct{}{}:
	default:
	}
}

func (c *colaNiveles) tomar() []AudioLevel {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.niveles
	c.niveles = nil
	return out
}

// cerrar descarta lo pendiente y lo que llegue después: el audio ya no decide nada.
func (c *colaNiveles) cerrar() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cerrada = true
	c.niveles = nil
}

func (s *Supervisor) setAwaiting(v bool) {
	s.mu.Lock()
	s.awaiting = v
	s.mu.Unlock()
}
