// Package pull es la fuente por URL: en vez de esperar a que OBS publique por RTMP,
// Splitstream va a buscar el video él mismo —un directo de YouTube, un HLS, un RTMP
// ajeno—, lo copia sin recodificar con ffmpeg y lo reparte a los destinos igual que si
// viniera de OBS.
//
// Lo que lo hace útil para una emisión diaria sin nadie delante es la lista de respaldo:
// las fuentes van en orden de prioridad y, si la que está al aire se congela o se cae,
// el supervisor pasa a la siguiente sin cerrar la sesión. Los destinos no se enteran: la
// conexión con cada plataforma sigue abierta y la línea de tiempo sigue avanzando
// (timeline.go), así que lo que ve el público es un salto de imagen, no un corte.
package pull

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aprendomx/splitstream/internal/relay"
)

// Source es una entrada de la lista, en orden de prioridad.
type Source struct {
	Name string
	URL  string
}

// Config es lo que hace falta para una sesión.
type Config struct {
	Sources []Source
	// StallTimeout es cuánto puede pasar sin un frame de video antes de dar la fuente
	// por congelada y pasar a la siguiente.
	StallTimeout time.Duration
	// EndGrace es cuánto se aguanta sin ninguna fuente al aire antes de cerrar la
	// sesión. Cubre los cortes breves de una fuente que vuelve sola.
	EndGrace time.Duration
	// WaitLive es cuánto se espera, al iniciar, a que alguna fuente esté en vivo. Es lo
	// que permite dejarlo armado unos minutos antes de la hora. 0 = no esperar.
	WaitLive time.Duration
	// PollInterval es cada cuánto se consulta el estado de las fuentes.
	PollInterval time.Duration
	// ReturnToPrimary hace que, si una fuente de más prioridad vuelve a estar en vivo,
	// se regrese a ella.
	ReturnToPrimary bool
	// MaxHeight acota la resolución que se pide a cada fuente (0 = 1080).
	MaxHeight int
	// Encode, si no es nil, recodifica el video en vez de copiarlo (runner.go).
	Encode *Encode
	// Reels, si no es nil, emite los reels de la carpeta desde el inicio hasta que el
	// directo tiene audio (espera_audio.go).
	Reels *ReelsConfig
	// Audio, si no es nil, mide el audio del directo: los destinos que conectan «al
	// iniciar el audio» esperan a que empiece. nil = no se mide. Quien llama pasa los
	// valores guardados tal cual (MaxWait 0 = sin límite); con Reels y Audio nil se usan
	// DefaultAudioThresholdDB y DefaultAudioMin.
	Audio *AudioWait
}

// Valores por defecto. Están pensados para un directo de YouTube por HLS, cuyos
// segmentos duran entre 2 y 5 segundos: un congelamiento menor de diez segundos suele
// ser un segmento que llegó tarde, no una caída.
const (
	DefaultStallTimeout = 12 * time.Second
	DefaultEndGrace     = 3 * time.Minute
	DefaultPollInterval = 30 * time.Second
	// maxSources acota la lista: cada fuente es un yt-dlp por consulta.
	maxSources = 8
)

// Engine es lo que el supervisor necesita del motor de retransmisión.
type Engine interface {
	StartURLSession(relay.URLSessionOpts) error
	ReleaseAudio()
	OnMessage(msg *relay.Message)
	OnPublishEnd()
}

// EventFunc deja constancia de algo que el usuario debe poder ver (registro del panel,
// webhooks). level es "info", "warn" o "error".
type EventFunc func(level, kind, message string)

// Deps son las dependencias del supervisor.
type Deps struct {
	Engine   Engine
	Resolver Resolver
	Runner   Runner
	Events   EventFunc
	Logger   *slog.Logger
	// HasAudio dice si un reel trae pista de audio (en producción FFmpeg.HasAudio). nil =
	// siempre.
	HasAudio func(path string) bool
	// now existe para los tests.
	now func() time.Time
}

// State es la fase en la que está el supervisor.
type State string

const (
	StateIdle      State = "idle"      // parado
	StateWaiting   State = "waiting"   // armado, esperando a que alguna fuente esté en vivo
	StateReels     State = "reels"     // emitiendo reels; ninguna fuente abierta
	StateLive      State = "live"      // emitiendo
	StateSwitching State = "switching" // la fuente al aire falló; buscando otra
	StateStopping  State = "stopping"  // cerrando
)

// SourceState es lo que el panel enseña de cada fuente.
type SourceState struct {
	Name      string     `json:"name"`
	URL       string     `json:"url"`
	Status    LiveStatus `json:"status"`
	VideoID   string     `json:"video_id,omitempty"`
	Title     string     `json:"title,omitempty"`
	Pinned    bool       `json:"pinned"`
	OnAir     bool       `json:"on_air"`
	LastError string     `json:"last_error,omitempty"`
	CheckedAt *time.Time `json:"checked_at,omitempty"`
}

// Status es la foto del supervisor.
type Status struct {
	State     State         `json:"state"`
	Current   int           `json:"current"` // índice de la fuente al aire, -1 si ninguna
	StartedAt *time.Time    `json:"started_at,omitempty"`
	WaitUntil *time.Time    `json:"wait_until,omitempty"`
	Switches  int           `json:"switches"`
	Sources   []SourceState `json:"sources"`
	// Reel es el nombre del reel en curso, si suenan.
	Reel string `json:"reel,omitempty"`
	// AwaitingAudio: hay un directo abierto y su audio aún no ha empezado.
	AwaitingAudio bool `json:"awaiting_audio"`
	// BlockedUntil: YouTube no atiende a esta conexión; no se le vuelve a preguntar hasta
	// entonces. nil si no hay bloqueo.
	BlockedUntil *time.Time `json:"blocked_until,omitempty"`
}

// minPollInterval acota la frecuencia de consulta: cada consulta es un yt-dlp por
// fuente. Es variable para que los tests no tengan que dormir segundos.
var minPollInterval = 5 * time.Second

// cooldown es cuánto se aparta una fuente que acaba de fallar mientras seguía apareciendo
// «en vivo»: sin él, una fuente congelada que YouTube aún da por viva se elegiría una y
// otra vez, y el respaldo no entraría nunca. Variable por los tests.
var cooldown = 45 * time.Second

// ErrRunning se devuelve al intentar iniciar con una sesión por URL ya en marcha.
var ErrRunning = errors.New("la fuente por URL ya está en marcha")

// ErrNoSources se devuelve al iniciar sin ninguna fuente.
var ErrNoSources = errors.New("no hay fuentes configuradas")

// Supervisor gobierna una sesión por URL a la vez.
type Supervisor struct {
	deps Deps
	log  *slog.Logger

	mu       sync.Mutex
	cancel   context.CancelFunc
	done     chan struct{}
	cfg      Config
	state    State
	current  int
	started  *time.Time
	waitTill *time.Time
	switches int
	sources  []SourceState
	cooling  []time.Time
	resolved []Resolved
	reelsOn  bool   // el reproductor de reels está en marcha
	reel     string // reel en curso
	awaiting bool   // directo abierto esperando el audio
	bloqueo  bloqueo
	// avisoCookies: ya se avisó en esta sesión de que YouTube rechazó las cookies.
	avisoCookies bool
	// turnoYT serializa las consultas a YouTube durante un bloqueo: basta una para saber
	// si sigue.
	turnoYT sync.Mutex
}

// New construye el supervisor.
func New(d Deps) *Supervisor {
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	if d.now == nil {
		d.now = time.Now
	}
	if d.Events == nil {
		d.Events = func(string, string, string) {}
	}
	return &Supervisor{deps: d, log: d.Logger, state: StateIdle, current: -1}
}

// normalize rellena los valores por defecto y acota los absurdos.
func (c Config) normalize() Config {
	if c.StallTimeout <= 0 {
		c.StallTimeout = DefaultStallTimeout
	}
	if c.EndGrace <= 0 {
		c.EndGrace = DefaultEndGrace
	}
	if c.PollInterval <= 0 {
		c.PollInterval = DefaultPollInterval
	}
	if c.PollInterval < minPollInterval {
		c.PollInterval = minPollInterval
	}
	if len(c.Sources) > maxSources {
		c.Sources = c.Sources[:maxSources]
	}
	if c.Reels != nil {
		// Reels y directo salen por la misma conexión: formato fijo siempre.
		enc := Encode{}
		if c.Encode != nil {
			enc = *c.Encode
		}
		enc.Fixed = true
		if enc.Kbps <= 0 {
			h := enc.MaxHeight
			if h <= 0 {
				h = c.MaxHeight
			}
			enc.Kbps = autoKbps(h)
		}
		if enc.KeyframeSeconds <= 0 {
			enc.KeyframeSeconds = defaultKeyframeSeconds
		}
		c.Encode = &enc
		if c.Audio == nil {
			c.Audio = &AudioWait{ThresholdDB: DefaultAudioThresholdDB, Min: DefaultAudioMin}
		}
	}
	return c
}

// Start arma una sesión con cfg. Vuelve enseguida: la espera, la emisión y los cambios de
// fuente ocurren en segundo plano, y Status dice cómo van. baseCtx es la vida del
// proceso; Stop o su cancelación terminan la sesión.
func (s *Supervisor) Start(baseCtx context.Context, cfg Config) error {
	cfg = cfg.normalize()
	if len(cfg.Sources) == 0 {
		return ErrNoSources
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		return ErrRunning
	}
	ctx, cancel := context.WithCancel(baseCtx)
	s.cancel = cancel
	s.done = make(chan struct{})
	s.cfg = cfg
	s.state = StateWaiting
	s.current = -1
	s.switches = 0
	s.started = nil
	now := s.deps.now()
	if cfg.WaitLive > 0 {
		t := now.Add(cfg.WaitLive)
		s.waitTill = &t
	} else {
		s.waitTill = nil
	}
	s.sources = make([]SourceState, len(cfg.Sources))
	for i, src := range cfg.Sources {
		s.sources[i] = SourceState{Name: src.Name, URL: src.URL, Status: StatusUnknown}
	}
	s.cooling = make([]time.Time, len(cfg.Sources))
	s.resolved = make([]Resolved, len(cfg.Sources))
	s.bloqueo = bloqueo{}
	s.avisoCookies = false
	go s.run(ctx, s.done)
	return nil
}

// Stop termina la sesión en curso y espera a que se cierre. Sin sesión no hace nada.
func (s *Supervisor) Stop() {
	s.mu.Lock()
	cancel, done := s.cancel, s.done
	if cancel != nil && s.state != StateIdle {
		s.state = StateStopping
	}
	s.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	<-done
}

// Running dice si hay una sesión armada o al aire.
func (s *Supervisor) Running() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cancel != nil
}

// Status devuelve la foto actual. Las rebanadas son copias.
func (s *Supervisor) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Status{State: s.state, Current: s.current, Switches: s.switches,
		StartedAt: s.started, WaitUntil: s.waitTill, Reel: s.reel, AwaitingAudio: s.awaiting}
	if s.reelsOn && s.current < 0 && (s.state == StateWaiting || s.state == StateSwitching) {
		st.State = StateReels
	}
	if s.bloqueo.activo() {
		t := s.bloqueo.hasta(s.topeBloqueo())
		st.BlockedUntil = &t
	}
	st.Sources = make([]SourceState, len(s.sources))
	copy(st.Sources, s.sources)
	for i := range st.Sources {
		st.Sources[i].OnAir = i == s.current && s.state == StateLive
	}
	return st
}

// run es la vida de una sesión.
func (s *Supervisor) run(ctx context.Context, done chan struct{}) {
	defer func() {
		s.mu.Lock()
		s.cancel = nil
		s.state = StateIdle
		s.current = -1
		s.waitTill = nil
		s.reelsOn, s.reel, s.awaiting = false, "", false
		s.bloqueo = bloqueo{}
		s.mu.Unlock()
		close(done)
	}()

	ses := &sesion{out: newSalida(s.deps.Engine, s.deps.now), audio: s.cfg.Audio}
	if ses.audio != nil {
		kf := time.Duration(0)
		if s.cfg.Encode != nil {
			kf = time.Duration(s.cfg.Encode.KeyframeSeconds) * time.Second
		}
		ses.keep = bufferKeep(kf, ses.audio.Min)
	}
	plazo := s.deps.now().Add(s.cfg.WaitLive)

	// 1. Con reels, la sesión se abre ya y los reels salen mientras se espera el directo;
	// los destinos que esperan el audio (y la grabación, si se pide) se retienen.
	abierta := false
	if s.cfg.Reels != nil {
		lista, err := ListReels(s.cfg.Reels.Dir)
		switch {
		case err != nil:
			s.deps.Events("warn", "url_source_reel_error", fmt.Sprintf("no se pudo leer la carpeta de reels: %v", err))
		case len(lista) == 0:
			s.deps.Events("warn", "url_source_reel_error", "la carpeta de reels está vacía: se espera el directo sin reels")
		default:
			if !s.abrirSesion(relay.URLSessionOpts{HoldForAudio: true, RecordAtAudio: s.cfg.Audio.RecordAtAudio}) {
				return
			}
			abierta = true
			defer s.deps.Engine.OnPublishEnd()
			s.arrancarReels(ctx, ses)
			// Va después del OnPublishEnd, así que corre antes: nada sale tras cerrar.
			defer ses.pararReels()
		}
	}

	// 2. Esperar a la primera fuente en vivo.
	idx, res, ok := s.waitFirst(ctx, plazo, abierta)
	if !ok {
		return
	}
	s.mu.Lock()
	s.waitTill = nil
	s.mu.Unlock()

	// 3. Abrir la sesión en el motor, si no se abrió ya para los reels. A partir de aquí
	// la ingesta RTMP y la cámara quedan rechazadas con «ya hay una emisión en curso».
	if !abierta {
		opts := relay.URLSessionOpts{HoldForAudio: s.cfg.Audio != nil}
		if s.cfg.Reels != nil { // reels activados con la carpeta vacía: graba igual desde el audio
			opts.RecordAtAudio = s.cfg.Audio.RecordAtAudio
		}
		if !s.abrirSesion(opts) {
			return
		}
		defer s.deps.Engine.OnPublishEnd()
	}

	// sinVideo es desde cuándo no sale video hacia los destinos. Se mide a lo largo de
	// los cambios, no por intento: un HLS directo que ya terminó se deja abrir y cierra
	// sin dar un frame, y sin esta cuenta se reabriría para siempre.
	var sinVideo time.Time
	for {
		// Antes del audio no se fija la emisión: un canal por /live que se cae en silencio
		// puede volver como otra emisión, y es la que hay que esperar. Se fija al pasar.
		if !ses.midiendo() {
			s.pin(idx, res)
		}
		s.mu.Lock()
		s.current = idx
		s.state = StateLive
		s.mu.Unlock()
		if ses.midiendo() && ses.reels != nil {
			// Detrás de los reels: aún no sale al aire; el aviso llega al pasar al directo.
			s.deps.Events("info", "url_source_live_found",
				fmt.Sprintf("directo encontrado: %s; esperando el audio", s.label(idx)))
		} else {
			s.deps.Events("info", "url_source_on_air", fmt.Sprintf("al aire: %s", s.label(idx)))
		}

		motivo, siguiente, dioVideo := s.play(ctx, idx, res, ses)
		if ctx.Err() != nil {
			s.deps.Events("info", "url_source_stopped", "fuente por URL detenida")
			return
		}
		if dioVideo || sinVideo.IsZero() {
			sinVideo = s.deps.now()
		}
		if siguiente != nil { // vuelve una fuente de más prioridad
			s.bumpSwitches()
			s.deps.Events("info", "url_source_switch",
				fmt.Sprintf("%s volvió a estar en vivo; se regresa a ella", s.label(siguiente.idx)))
			idx, res = siguiente.idx, siguiente.res
			continue
		}
		s.markCooling(idx)
		s.mu.Lock()
		s.current = -1
		s.state = StateSwitching
		s.mu.Unlock()
		s.deps.Events("warn", "url_source_lost", fmt.Sprintf("%s: %s", s.label(idx), motivo))

		// 4. Buscar la siguiente. La sesión sigue abierta mientras tanto.
		found := false
		for !found {
			ses.revisarReels()
			// Con los reels sonando (el audio aún no empezó), un directo que se cae no
			// adelanta el fin: se espera hasta el más tardío de WaitLive y caída+EndGrace.
			if s.deps.now().Sub(sinVideo) >= s.cfg.EndGrace && (ses.reels == nil || !s.deps.now().Before(plazo)) {
				s.deps.Events("info", "url_source_ended",
					fmt.Sprintf("sin video desde hace %s: fin de la sesión", s.cfg.EndGrace))
				return
			}
			s.probeAll(ctx)
			if ctx.Err() != nil {
				s.deps.Events("info", "url_source_stopped", "fuente por URL detenida")
				return
			}
			// Antes del audio, como en la espera inicial: solo el plazo termina la sesión.
			if !ses.midiendo() && s.allEnded() {
				s.deps.Events("info", "url_source_ended", "ninguna fuente sigue en vivo: fin de la sesión")
				return
			}
			if n, r, ok := s.pick(-1); ok {
				if n == idx {
					s.deps.Events("info", "url_source_retry", fmt.Sprintf("reintentando %s", s.label(n)))
				} else {
					s.bumpSwitches()
					s.deps.Events("warn", "url_source_failover", fmt.Sprintf("cambio a %s", s.label(n)))
				}
				idx, res, found = n, r, true
				break
			}
			if !s.sleep(ctx, minDur(s.cfg.PollInterval, 10*time.Second)) {
				s.deps.Events("info", "url_source_stopped", "fuente por URL detenida")
				return
			}
		}
	}
}

// abrirSesion abre la sesión en el motor y anota cuándo empezó. Si no puede, lo deja
// dicho en los eventos y devuelve false.
func (s *Supervisor) abrirSesion(opts relay.URLSessionOpts) bool {
	if err := s.deps.Engine.StartURLSession(opts); err != nil {
		if errors.Is(err, relay.ErrSessionInProgress) {
			s.deps.Events("error", "url_source_busy", "la fuente por URL no pudo empezar: ya hay una emisión en curso")
		} else {
			s.deps.Events("error", "url_source_failed", "la fuente por URL no pudo abrir la sesión: "+err.Error())
		}
		return false
	}
	now := s.deps.now()
	s.mu.Lock()
	s.started = &now
	s.mu.Unlock()
	return true
}

// waitFirst consulta las fuentes hasta que una esté en vivo o venza el plazo. abierta dice
// si la sesión ya está abierta (con reels), solo para explicar bien el final.
func (s *Supervisor) waitFirst(ctx context.Context, deadline time.Time, abierta bool) (int, Resolved, bool) {
	avisado := false
	for {
		s.probeAll(ctx)
		if ctx.Err() != nil {
			return 0, Resolved{}, false
		}
		if i, r, ok := s.pick(-1); ok {
			return i, r, true
		}
		if !s.deps.now().Before(deadline) {
			msg := "ninguna fuente estaba en vivo; la fuente por URL no arrancó"
			if abierta {
				msg = "ninguna fuente llegó a estar en vivo a tiempo: fin de la sesión"
			}
			s.deps.Events("warn", "url_source_none_live", msg)
			return 0, Resolved{}, false
		}
		if !avisado {
			s.deps.Events("info", "url_source_waiting", "fuente por URL armada: esperando a que alguna fuente esté en vivo")
			avisado = true
		}
		if !s.sleep(ctx, s.cfg.PollInterval) {
			return 0, Resolved{}, false
		}
	}
}

type candidate struct {
	idx int
	res Resolved
}

// play reenvía una fuente hasta que falle, se congele, la desplace otra de más prioridad
// o se cancele ctx. Devuelve el motivo del fin o, si fue un regreso, la fuente a la que
// regresar; dioVideo dice si llegó a salir al menos un frame (o, mientras suenan los
// reels, a guardarse en el búfer).
//
// Si hay que esperar el audio (ses.midiendo), mide el nivel del directo. Con reels sonando,
// el directo no sale: se guarda en el búfer hasta que empieza el audio, y entonces
// alDirecto corta los reels y saca lo guardado desde el keyframe anterior al primer sonido.
// Sin reels sale desde el principio y el audio solo decide cuándo se conectan los destinos
// que lo esperan.
func (s *Supervisor) play(ctx context.Context, idx int, res Resolved, ses *sesion) (motivo string, regreso *candidate, dioVideo bool) {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	ses.revisarReels()
	spec := OpenSpec{Media: res.MediaURL, Audio: res.AudioURL, Encode: s.cfg.Encode}
	var esp *esperaDirecto
	if ses.midiendo() {
		esp = ses.nuevaEspera()
		spec.OnAudioLevel = esp.niveles.poner
	}
	stream, wait, err := s.deps.Runner.Open(runCtx, spec)
	if err != nil {
		return err.Error(), nil, false
	}
	// Con reels sonando la salida es suya: el segmento del directo empieza en el cambio.
	if esp == nil || esp.buf == nil {
		ses.out.segmento()
	}

	type item struct {
		msg *relay.Message
		err error
	}
	ch := make(chan item, ses.capacidadCola(esp))
	// llegada es cuándo llegó de ffmpeg el último frame de vídeo, en UnixNano. El detector
	// de congelamiento mira esto y no lo que ya salió hacia los destinos: con el reparto a
	// ritmo real (pacer.go) lo que sale va unos segundos por detrás de lo que llega, y
	// medir la salida retrasaría el cambio de fuente esos segundos.
	var llegada atomic.Int64
	llegada.Store(s.deps.now().UnixNano())
	recibioVideo := atomic.Bool{}
	go func() {
		defer close(ch)
		d := newDemuxer(stream)
		for {
			m, err := d.next()
			if err == nil && m.Kind == relay.KindVideo && !m.IsSeqHeader {
				llegada.Store(s.deps.now().UnixNano())
				recibioVideo.Store(true)
			}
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
	// Al salir: matar ffmpeg (cancel), cerrar su salida para desbloquear al lector y
	// recoger el proceso para no dejar zombis.
	defer func() {
		cancel()
		_ = stream.Close()
		for range ch {
		}
		_ = wait()
	}()

	revisar := s.cfg.StallTimeout / 4
	if revisar > time.Second {
		revisar = time.Second
	}
	stall := time.NewTicker(revisar)
	defer stall.Stop()
	// El regreso a una fuente de más prioridad se consulta en otra goroutine: yt-dlp
	// tarda segundos, y hacerlo dentro de este bucle frenaría el reenvío y podría
	// disparar el detector de congelamiento sobre una fuente sana.
	var preempt chan candidate
	var sondeo sync.WaitGroup
	// Se espera al sondeo antes de volver: si no, una consulta en vuelo podría seguir
	// corriendo después de que Stop haya devuelto. Cancelar ANTES de esperar: los defer
	// corren al revés, y este va antes que el cancel de arriba.
	defer func() {
		cancel()
		sondeo.Wait()
	}()
	if s.cfg.ReturnToPrimary && idx > 0 {
		preempt = make(chan candidate, 1)
		sondeo.Add(1)
		go func() {
			defer sondeo.Done()
			t := time.NewTicker(s.cfg.PollInterval)
			defer t.Stop()
			for {
				select {
				case <-runCtx.Done():
					return
				case <-t.C:
				}
				s.probeRange(runCtx, 0, idx)
				if n, r, ok := s.pick(idx); ok {
					select {
					case preempt <- candidate{n, r}:
					default:
					}
					return
				}
			}
		}()
	}

	// Espera del audio de esta apertura.
	var avisoNiveles <-chan struct{}
	var maxEspera <-chan time.Time
	if esp != nil {
		s.setAwaiting(true)
		defer s.setAwaiting(false)
		defer esp.niveles.cerrar()
		avisoNiveles = esp.niveles.aviso
		if ses.audio.MaxWait > 0 {
			t := time.NewTimer(ses.audio.MaxWait)
			defer t.Stop()
			maxEspera = t.C
		}
	}
	// pasar cambia al directo; tras él no se mide más.
	pasar := func(ts uint32) (*candidate, bool) {
		avisoNiveles, maxEspera = nil, nil
		s.pin(idx, res)
		c, ok := s.alDirecto(ctx, ses, esp, ts, preempt)
		esp = nil
		return c, ok
	}
	vioVideo := false
	// cortado es el final cuando la salida no pudo seguir: un regreso o la cancelación.
	cortado := func(c *candidate) (string, *candidate, bool) {
		if c != nil {
			return "", c, vioVideo
		}
		return "detenida", nil, vioVideo
	}

	for {
		select {
		case <-ctx.Done():
			return "detenida", nil, vioVideo
		case <-stall.C:
			if s.deps.now().Sub(time.Unix(0, llegada.Load())) < s.cfg.StallTimeout {
				continue
			}
			if !recibioVideo.Load() {
				return "no llegó video", nil, false
			}
			return fmt.Sprintf("sin video durante %s", s.cfg.StallTimeout), nil, true
		case c := <-preempt:
			return "", &c, vioVideo
		case <-avisoNiveles:
			ts, ok := esp.alimentar()
			if !ok {
				continue
			}
			s.deps.Events("info", "url_source_audio_start", fmt.Sprintf("%s: empezó el audio del directo", s.label(idx)))
			if c, ok := pasar(ts); !ok {
				return cortado(c)
			}
		case <-maxEspera:
			s.deps.Events("warn", "url_source_audio_timeout",
				fmt.Sprintf("%s: sin audio tras %s en vivo; se pasa al directo igual", s.label(idx), ses.audio.MaxWait))
			// Sin inicio del audio, el directo empieza ya: en el último keyframe guardado.
			if c, ok := pasar(math.MaxUint32); !ok {
				return cortado(c)
			}
		case <-ses.finReels():
			// Ningún reel dio video: se sigue como sin reels, y lo guardado sale ya.
			ses.reels = nil
			if esp != nil && esp.buf != nil {
				guardado := esp.buf.from(math.MaxUint32)
				esp.buf = nil
				if c, ok := s.emitirGuardado(ctx, ses, guardado, preempt); !ok {
					return cortado(c)
				}
			}
		case it, abierto := <-ch:
			if !abierto {
				return "la fuente terminó", nil, vioVideo
			}
			if it.err != nil {
				if errors.Is(it.err, io.EOF) {
					if werr := wait(); werr != nil {
						return werr.Error(), nil, vioVideo
					}
					return "la fuente terminó", nil, vioVideo
				}
				return it.err.Error(), nil, vioVideo
			}
			m := it.msg
			esVideo := m.Kind == relay.KindVideo && !m.IsSeqHeader
			if esp != nil {
				esp.observar(m)
				if esp.buf != nil {
					esp.buf.push(m)
					vioVideo = vioVideo || esVideo
					continue
				}
			}
			if c, ok := ses.out.enviar(ctx, m, preempt); !ok {
				return cortado(c)
			}
			vioVideo = vioVideo || esVideo
		}
	}
}

// probeAll consulta todas las fuentes que no estén en enfriamiento.
func (s *Supervisor) probeAll(ctx context.Context) { s.probeRange(ctx, 0, len(s.cfg.Sources)) }

// probeRange consulta las fuentes [from, to) en paralelo: con tres fuentes y un yt-dlp
// de varios segundos cada una, consultarlas en fila triplicaría lo que tarda en entrar
// el respaldo.
func (s *Supervisor) probeRange(ctx context.Context, from, to int) {
	if to > len(s.cfg.Sources) {
		to = len(s.cfg.Sources)
	}
	var wg sync.WaitGroup
	for i := from; i < to; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s.probeOne(ctx, i)
		}(i)
	}
	wg.Wait()
}

func (s *Supervisor) probeOne(ctx context.Context, i int) {
	youtube := esYouTube(s.cfg.Sources[i].URL)
	if youtube {
		s.mu.Lock()
		bloqueado := s.bloqueo.activo()
		s.mu.Unlock()
		if bloqueado {
			s.turnoYT.Lock()
			defer s.turnoYT.Unlock()
			if s.saltarPorBloqueo(i) {
				return
			}
		}
	}
	s.mu.Lock()
	pinned := ""
	if s.sources[i].Pinned {
		pinned = s.sources[i].VideoID
	}
	s.mu.Unlock()
	inicio := s.deps.now()
	res, err := s.deps.Resolver.Resolve(ctx, s.cfg.Sources[i].URL, pinned, s.cfg.MaxHeight)
	if ctx.Err() != nil {
		return
	}
	if youtube {
		s.anotarBloqueo(inicio, err)
		s.avisarCookiesRechazadas(res.CookiesRechazadas)
	}
	now := s.deps.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	st := &s.sources[i]
	st.CheckedAt = &now
	st.LastError = ""
	if err != nil {
		st.LastError = err.Error()
		if res.Status == "" || res.Status == StatusLive {
			res.Status = StatusError
		}
		res.MediaURL = ""
	}
	// Una fuente fijada que ahora reporta OTRO video es otra emisión: para esta sesión,
	// la que teníamos terminó. Pasa con los canales que se resuelven por /live.
	if st.Pinned && res.VideoID != "" && res.VideoID != st.VideoID {
		res.Status = StatusEnded
		res.MediaURL = ""
	}
	st.Status = res.Status
	if res.Title != "" {
		st.Title = res.Title
	}
	if !st.Pinned && res.VideoID != "" {
		st.VideoID = res.VideoID
	}
	s.resolved[i] = res
}

// pick elige la fuente en vivo de más prioridad por encima de before (-1 = cualquiera).
// Las que están en enfriamiento solo cuentan si no queda ninguna otra.
func (s *Supervisor) pick(before int) (int, Resolved, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	limit := len(s.sources)
	if before >= 0 {
		limit = before
	}
	now := s.deps.now()
	enfriando := -1
	for i := 0; i < limit; i++ {
		if s.sources[i].Status != StatusLive || s.resolved[i].MediaURL == "" {
			continue
		}
		if now.Before(s.cooling[i]) {
			if enfriando < 0 {
				enfriando = i
			}
			continue
		}
		return i, s.resolved[i], true
	}
	if enfriando >= 0 && before < 0 {
		return enfriando, s.resolved[enfriando], true
	}
	return 0, Resolved{}, false
}

// pin fija la emisión de la fuente para el resto de la sesión.
func (s *Supervisor) pin(idx int, res Resolved) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := &s.sources[idx]
	if !st.Pinned && res.VideoID != "" {
		st.Pinned = true
		st.VideoID = res.VideoID
	}
}

// allEnded dice si ya no hay nada que esperar: todas las fuentes fijadas terminaron su
// emisión y ninguna de las demás está en vivo. Sin esto, la sesión tendría que agotar
// EndGrace incluso cuando ya es seguro que el programa acabó.
func (s *Supervisor) allEnded() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	alguna := false
	for _, st := range s.sources {
		if st.Pinned {
			alguna = true
			if st.Status != StatusEnded {
				return false
			}
		} else if st.Status == StatusLive {
			return false
		}
	}
	return alguna
}

func (s *Supervisor) markCooling(idx int) {
	s.mu.Lock()
	s.cooling[idx] = s.deps.now().Add(cooldown)
	s.mu.Unlock()
}

func (s *Supervisor) bumpSwitches() {
	s.mu.Lock()
	s.switches++
	s.mu.Unlock()
}

func (s *Supervisor) label(idx int) string {
	src := s.cfg.Sources[idx]
	if src.Name != "" {
		return src.Name
	}
	return src.URL
}

func (s *Supervisor) sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func minDur(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
