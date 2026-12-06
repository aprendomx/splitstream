package pull

import (
	"context"
	"encoding/binary"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aprendomx/splitstream/internal/relay"
)

func init() {
	minPollInterval = 5 * time.Millisecond
	cooldown = 80 * time.Millisecond
}

// --- dobles -----------------------------------------------------------------------

type fakeResolver struct {
	mu    sync.Mutex
	state map[string]Resolved
	calls map[string]int
}

func newFakeResolver() *fakeResolver {
	return &fakeResolver{state: map[string]Resolved{}, calls: map[string]int{}}
}

func (f *fakeResolver) set(url string, st LiveStatus, videoID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := Resolved{Status: st, VideoID: videoID}
	if st == StatusLive {
		r.MediaURL = "media:" + url
	}
	f.state[url] = r
}

func (f *fakeResolver) Resolve(_ context.Context, url, _ string, _ int) (Resolved, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[url]++
	r, ok := f.state[url]
	if !ok {
		return Resolved{Status: StatusOffline}, nil
	}
	return r, nil
}

// fakeRunner sirve FLV sintético. Cada media URL tiene un modo: "ok" emite sin parar,
// "stall" emite unos frames y se calla con la conexión abierta, "eof" emite unos frames y
// cierra, "mudo" da solo el preámbulo y se calla. Con un planDirecto (setLive) emite a
// ritmo real y mide el audio.
type fakeRunner struct {
	mu       sync.Mutex
	modes    map[string]string
	plans    map[string]planDirecto
	opens    map[string]int
	openedAt map[string]time.Time // primera apertura
	specs    map[string]OpenSpec  // el último OpenSpec recibido, por "media:"+ruta
	total    int                  // procesos abiertos
	waited   int                  // procesos recogidos con wait
	bloqueo  time.Duration        // lo más que llegó a bloquearse una escritura de un directo
}

// planDirecto describe un directo a ritmo real: un frame de vídeo y uno de audio cada
// pasoRT ms (timestamps n·pasoRT, keyframe cada 30 frames) y, si se mide, un nivel de audio
// cada 100 ms con el reloj desplazado desfaseNiveles respecto al FLV.
type planDirecto struct {
	suenaDesde int // frame desde el que el audio suena a −20 dB; <0 = siempre en silencio
	cortaEn    int // frame en el que la fuente se cierra; 0 = no se cierra
}

const (
	pasoRT         = 5
	desfaseNiveles = 1400 * time.Millisecond
)

func newFakeRunner() *fakeRunner {
	return &fakeRunner{modes: map[string]string{}, plans: map[string]planDirecto{}, opens: map[string]int{},
		openedAt: map[string]time.Time{}, specs: map[string]OpenSpec{}}
}

func (f *fakeRunner) setLive(url string, p planDirecto) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.plans["media:"+url] = p
}

func (f *fakeRunner) firstOpen(url string) time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.openedAt["media:"+url]
}

func (f *fakeRunner) procesos() (total, waited int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.total, f.waited
}

func (f *fakeRunner) maxBloqueo() time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bloqueo
}

func (f *fakeRunner) lastSpec(media string) OpenSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.specs["media:"+media]
}

func (f *fakeRunner) setMode(url, mode string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.modes["media:"+url] = mode
}

func (f *fakeRunner) openCount(url string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opens["media:"+url]
}

func (f *fakeRunner) Open(ctx context.Context, spec OpenSpec) (io.ReadCloser, func() error, error) {
	media := spec.Media
	if spec.Reel { // las rutas de reel se registran con el mismo prefijo que setMode
		media = "media:" + media
	}
	f.mu.Lock()
	mode := f.modes[media]
	plan, conPlan := f.plans[media]
	f.opens[media]++
	if _, ok := f.openedAt[media]; !ok {
		f.openedAt[media] = time.Now()
	}
	f.specs[media] = spec
	f.total++
	f.mu.Unlock()
	if mode == "" {
		mode = "ok"
	}
	marca := byte('L')
	if spec.Reel {
		marca = 'R'
	}
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		w := newFLVWriter(pw)
		w.marca = marca
		if mode == "dead" { // abre y cierra sin dar nada: un HLS que ya terminó
			_ = pw.Close()
			return
		}
		if err := w.preamble(); err != nil {
			return
		}
		if conPlan {
			f.directo(ctx, w, pw, plan, spec.OnAudioLevel)
			return
		}
		if mode == "mudo" {
			<-ctx.Done()
			_ = pw.CloseWithError(ctx.Err())
			return
		}
		if mode == "burst" || mode == "burststall" {
			// Como un HLS en vivo: 3 s de media de golpe.
			for n := 0; n < 90; n++ {
				if err := w.frame(n, uint32(n*33)); err != nil {
					return
				}
			}
			if mode == "burst" {
				_ = pw.Close()
				return
			}
			<-ctx.Done()
			_ = pw.CloseWithError(ctx.Err())
			return
		}
		// Los timestamps de cada proceso arrancan en 0, como los de ffmpeg.
		for n := 0; ; n++ {
			if mode != "ok" && n == 5 {
				if mode == "eof" {
					_ = pw.Close()
					return
				}
				<-ctx.Done() // stall: conexión abierta, sin datos
				_ = pw.CloseWithError(ctx.Err())
				return
			}
			if err := w.frame(n, uint32(n*33)); err != nil {
				return
			}
			select {
			case <-ctx.Done():
				_ = pw.CloseWithError(ctx.Err())
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	var once sync.Once
	return pr, func() error {
		<-done
		once.Do(func() {
			f.mu.Lock()
			f.waited++
			f.mu.Unlock()
		})
		return nil
	}, nil
}

// directo emite a ritmo real según plan.
func (f *fakeRunner) directo(ctx context.Context, w *flvWriter, pw *io.PipeWriter, p planDirecto, nivel func(AudioLevel)) {
	for n := 0; ; n++ {
		if p.cortaEn > 0 && n == p.cortaEn {
			_ = pw.Close()
			return
		}
		if nivel != nil && n%(100/pasoRT) == 0 {
			db := math.Inf(-1)
			if p.suenaDesde >= 0 && n >= p.suenaDesde {
				db = -20
			}
			nivel(AudioLevel{PTS: desfaseNiveles + time.Duration(n*pasoRT)*time.Millisecond, RMSdB: db})
		}
		t0 := time.Now()
		if err := w.frame(n, uint32(n*pasoRT)); err != nil {
			return
		}
		if d := time.Since(t0); d > 0 {
			f.mu.Lock()
			f.bloqueo = max(f.bloqueo, d)
			f.mu.Unlock()
		}
		select {
		case <-ctx.Done():
			_ = pw.CloseWithError(ctx.Err())
			return
		case <-time.After(pasoRT * time.Millisecond):
		}
	}
}

// origenFrame devuelve la marca ('R' reel, 'L' directo) y el timestamp de entrada de un frame
// de vídeo del fakeRunner.
func origenFrame(m relay.Message) (marca byte, ts uint32, ok bool) {
	if m.Kind != relay.KindVideo || m.IsSeqHeader || len(m.Payload) < 15 {
		return 0, 0, false
	}
	return m.Payload[10], binary.BigEndian.Uint32(m.Payload[11:15]), true
}

type fakeEngine struct {
	mu        sync.Mutex
	vidAt     []time.Time
	starts    int
	ends      int
	busy      bool
	msgs      []relay.Message
	lastVid   uint32
	retroces  int
	opts      []relay.URLSessionOpts
	releases  int
	releaseAt time.Time
	msgsAlLib int // mensajes recibidos cuando llegó ReleaseAudio
}

func (e *fakeEngine) ReleaseAudio() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.releases++
	e.releaseAt = time.Now()
	e.msgsAlLib = len(e.msgs)
}

func (e *fakeEngine) StartURLSession(o relay.URLSessionOpts) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.busy {
		return relay.ErrSessionInProgress
	}
	e.starts++
	e.opts = append(e.opts, o)
	return nil
}

func (e *fakeEngine) released() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.releases
}

// copia devuelve los mensajes recibidos hasta ahora.
func (e *fakeEngine) copia() []relay.Message {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]relay.Message(nil), e.msgs...)
}

// directos cuenta los frames de vídeo del directo (marca 'L') en msgs.
func directos(msgs []relay.Message) int {
	n := 0
	for _, m := range msgs {
		if marca, _, ok := origenFrame(m); ok && marca == 'L' {
			n++
		}
	}
	return n
}

func (e *fakeEngine) OnMessage(m *relay.Message) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if m.Kind == relay.KindVideo && !m.IsSeqHeader {
		if m.Timestamp < e.lastVid {
			e.retroces++
		}
		e.lastVid = m.Timestamp
		e.vidAt = append(e.vidAt, time.Now())
	}
	e.msgs = append(e.msgs, *m)
}

func (e *fakeEngine) OnPublishEnd() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ends++
}

func (e *fakeEngine) counts() (starts, ends, msgs, retroces int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.starts, e.ends, len(e.msgs), e.retroces
}

type eventLog struct {
	mu    sync.Mutex
	kinds []string
	at    map[string]time.Time // primera vez de cada tipo
}

func (l *eventLog) add(_, kind, _ string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.kinds = append(l.kinds, kind)
	if l.at == nil {
		l.at = map[string]time.Time{}
	}
	if _, ok := l.at[kind]; !ok {
		l.at[kind] = time.Now()
	}
}

func (l *eventLog) first(kind string) time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.at[kind]
}

func (l *eventLog) has(kind string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, k := range l.kinds {
		if k == kind {
			return true
		}
	}
	return false
}

type harness struct {
	res *fakeResolver
	run *fakeRunner
	eng *fakeEngine
	ev  *eventLog
	sup *Supervisor
}

func newHarness() *harness {
	h := &harness{res: newFakeResolver(), run: newFakeRunner(), eng: &fakeEngine{}, ev: &eventLog{}}
	h.sup = New(Deps{Engine: h.eng, Resolver: h.res, Runner: h.run, Events: h.ev.add})
	return h
}

func testConfig(urls ...string) Config {
	c := Config{StallTimeout: 60 * time.Millisecond, EndGrace: time.Hour, PollInterval: 15 * time.Millisecond}
	for _, u := range urls {
		c.Sources = append(c.Sources, Source{Name: strings.ToUpper(u), URL: u})
	}
	return c
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no ocurrió: %s", what)
}

// --- escenarios ---------------------------------------------------------------------

func TestRespaldoAlCongelarseSinCerrarLaSesion(t *testing.T) {
	h := newHarness()
	h.res.set("a", StatusLive, "va")
	h.res.set("b", StatusLive, "vb")
	h.run.setMode("a", "stall")

	if err := h.sup.Start(context.Background(), testConfig("a", "b")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "pasar a la fuente b", func() bool { return h.sup.Status().Current == 1 })
	eventually(t, "recibir media de b", func() bool { return h.run.openCount("b") == 1 })
	time.Sleep(50 * time.Millisecond)

	starts, ends, msgs, retroces := h.eng.counts()
	if starts != 1 || ends != 0 {
		t.Errorf("sesiones abiertas=%d cerradas=%d; el cambio de fuente no debe tocar la sesión", starts, ends)
	}
	if msgs == 0 || retroces != 0 {
		t.Errorf("mensajes=%d retrocesos=%d; la línea de tiempo nunca debe retroceder", msgs, retroces)
	}
	if !h.ev.has("url_source_lost") || !h.ev.has("url_source_failover") {
		t.Errorf("faltan eventos del cambio: %v", h.ev.kinds)
	}
	st := h.sup.Status()
	if st.State != StateLive || !st.Sources[1].OnAir || st.Switches != 1 {
		t.Errorf("estado = %+v", st)
	}

	h.sup.Stop()
	if _, ends, _, _ := h.eng.counts(); ends != 1 {
		t.Errorf("Stop debe cerrar la sesión una vez, cerró %d", ends)
	}
	if h.sup.Status().State != StateIdle {
		t.Error("tras Stop el supervisor debe quedar parado")
	}
}

func TestFinCuandoLasEmisionesFijadasTerminan(t *testing.T) {
	h := newHarness()
	h.res.set("a", StatusLive, "va")
	h.run.setMode("a", "eof")
	// Cuando la fuente cierra, YouTube ya la da por terminada.
	go func() {
		eventually(t, "abrir a", func() bool { return h.run.openCount("a") >= 1 })
		h.res.set("a", StatusEnded, "va")
	}()

	if err := h.sup.Start(context.Background(), testConfig("a", "b")); err != nil {
		t.Fatal(err)
	}
	// EndGrace es una hora: si termina, es porque supo que ya no había nada que esperar.
	eventually(t, "cerrar la sesión", func() bool { _, e, _, _ := h.eng.counts(); return e == 1 })
	if !h.ev.has("url_source_ended") {
		t.Errorf("falta url_source_ended: %v", h.ev.kinds)
	}
	eventually(t, "quedar parado", func() bool { return !h.sup.Running() })
}

func TestOtraEmisionDelMismoCanalNoCuenta(t *testing.T) {
	h := newHarness()
	h.res.set("a", StatusLive, "va")
	h.run.setMode("a", "eof")
	go func() {
		eventually(t, "abrir a", func() bool { return h.run.openCount("a") >= 1 })
		// El canal empieza OTRO directo: /live ya resuelve a otro video.
		h.res.set("a", StatusLive, "otro")
	}()
	if err := h.sup.Start(context.Background(), testConfig("a")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "cerrar la sesión", func() bool { _, e, _, _ := h.eng.counts(); return e == 1 })
	if n := h.run.openCount("a"); n > 2 {
		t.Errorf("reabrió la fuente %d veces: el video nuevo no es la emisión fijada", n)
	}
}

func TestEsperaAQueEmpiece(t *testing.T) {
	h := newHarness()
	h.res.set("a", StatusOffline, "")
	cfg := testConfig("a")
	cfg.WaitLive = time.Minute
	if err := h.sup.Start(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	eventually(t, "quedar esperando", func() bool { return h.sup.Status().State == StateWaiting })
	if s, _, _, _ := h.eng.counts(); s != 0 {
		t.Fatal("no debe abrir sesión antes de que haya una fuente en vivo")
	}
	if h.sup.Status().WaitUntil == nil {
		t.Error("el estado debe decir hasta cuándo espera")
	}
	h.res.set("a", StatusLive, "va")
	eventually(t, "empezar", func() bool { return h.sup.Status().State == StateLive })
	h.sup.Stop()
}

func TestSinFuenteEnVivoNoArranca(t *testing.T) {
	h := newHarness()
	if err := h.sup.Start(context.Background(), testConfig("a", "b")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "rendirse", func() bool { return !h.sup.Running() })
	if s, _, _, _ := h.eng.counts(); s != 0 {
		t.Error("abrió sesión sin fuentes en vivo")
	}
	if !h.ev.has("url_source_none_live") {
		t.Errorf("falta url_source_none_live: %v", h.ev.kinds)
	}
}

func TestRegresaALaPrincipal(t *testing.T) {
	h := newHarness()
	h.res.set("a", StatusLive, "va")
	h.res.set("b", StatusLive, "vb")
	h.run.setMode("a", "stall")
	cfg := testConfig("a", "b")
	cfg.ReturnToPrimary = true
	if err := h.sup.Start(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	eventually(t, "pasar a b", func() bool { return h.sup.Status().Current == 1 })
	h.run.setMode("a", "ok") // la principal se recupera
	eventually(t, "regresar a a", func() bool {
		st := h.sup.Status()
		return st.Current == 0 && st.Switches >= 2
	})
	if !h.ev.has("url_source_switch") {
		t.Errorf("falta url_source_switch: %v", h.ev.kinds)
	}
	if _, _, _, r := h.eng.counts(); r != 0 {
		t.Errorf("la línea de tiempo retrocedió %d veces", r)
	}
	h.sup.Stop()
}

func TestSinRegresoSeQuedaEnElRespaldo(t *testing.T) {
	h := newHarness()
	h.res.set("a", StatusLive, "va")
	h.res.set("b", StatusLive, "vb")
	h.run.setMode("a", "stall")
	if err := h.sup.Start(context.Background(), testConfig("a", "b")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "pasar a b", func() bool { return h.sup.Status().Current == 1 })
	h.run.setMode("a", "ok")
	time.Sleep(200 * time.Millisecond)
	if c := h.sup.Status().Current; c != 1 {
		t.Errorf("current = %d; sin ReturnToPrimary debe quedarse en el respaldo", c)
	}
	h.sup.Stop()
}

func TestMotorOcupado(t *testing.T) {
	h := newHarness()
	h.eng.busy = true
	h.res.set("a", StatusLive, "va")
	if err := h.sup.Start(context.Background(), testConfig("a")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "rendirse", func() bool { return !h.sup.Running() })
	if !h.ev.has("url_source_busy") {
		t.Errorf("falta url_source_busy: %v", h.ev.kinds)
	}
	if _, e, _, _ := h.eng.counts(); e != 0 {
		t.Error("no debe cerrar una sesión que no abrió")
	}
}

func TestStartDobleYSinFuentes(t *testing.T) {
	h := newHarness()
	if err := h.sup.Start(context.Background(), Config{}); err != ErrNoSources {
		t.Errorf("err = %v, quería ErrNoSources", err)
	}
	h.res.set("a", StatusLive, "va")
	if err := h.sup.Start(context.Background(), testConfig("a")); err != nil {
		t.Fatal(err)
	}
	if err := h.sup.Start(context.Background(), testConfig("a")); err != ErrRunning {
		t.Errorf("err = %v, quería ErrRunning", err)
	}
	h.sup.Stop()
	h.sup.Stop() // idempotente
}

func TestCancelarElContextoDelProcesoCierraLaSesion(t *testing.T) {
	h := newHarness()
	h.res.set("a", StatusLive, "va")
	ctx, cancel := context.WithCancel(context.Background())
	if err := h.sup.Start(ctx, testConfig("a")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "al aire", func() bool { return h.sup.Status().State == StateLive })
	cancel()
	eventually(t, "cerrar", func() bool { _, e, _, _ := h.eng.counts(); return e == 1 })
}

// TestUnFlujoDirectoTerminadoNoSeReabrePorSiempre: un HLS o RTMP directo no dice si
// terminó; se sigue dando por «en vivo». Lo que cierra la sesión es que deje de salir
// video durante EndGrace.
func TestUnFlujoDirectoTerminadoNoSeReabrePorSiempre(t *testing.T) {
	h := newHarness()
	h.res.set("a", StatusLive, "a")
	h.run.setMode("a", "eof")
	cfg := testConfig("a")
	cfg.EndGrace = 300 * time.Millisecond
	if err := h.sup.Start(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	eventually(t, "abrir a", func() bool { return h.run.openCount("a") >= 1 })
	h.run.setMode("a", "dead")
	eventually(t, "cerrar la sesión", func() bool { _, e, _, _ := h.eng.counts(); return e == 1 })
	if !h.ev.has("url_source_ended") {
		t.Errorf("falta url_source_ended: %v", h.ev.kinds)
	}
}

// TestRespaldoQueSeCongelaConRegresoActivo: con ReturnToPrimary, el respaldo al aire
// tiene una goroutine de sondeo. Si el respaldo se congela mientras la principal sigue
// caída, play tiene que volver igual (regresión de un interbloqueo entre la espera del
// sondeo y la cancelación de su contexto).
func TestRespaldoQueSeCongelaConRegresoActivo(t *testing.T) {
	h := newHarness()
	h.res.set("a", StatusLive, "va")
	h.res.set("b", StatusLive, "vb")
	h.run.setMode("a", "stall")
	h.run.setMode("b", "stall")
	cfg := testConfig("a", "b")
	cfg.ReturnToPrimary = true
	if err := h.sup.Start(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	eventually(t, "pasar a b", func() bool { return h.run.openCount("b") >= 1 })
	// La principal sigue caída: el sondeo de regreso nunca encuentra a dónde volver.
	h.res.set("a", StatusOffline, "")
	eventually(t, "salir de b tras congelarse", func() bool { return h.run.openCount("b") >= 2 })
	done := make(chan struct{})
	go func() { h.sup.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop no volvió: interbloqueo")
	}
}

// TestUnaRafagaSaleARitmoReal: 3 s de media que ffmpeg suelta de golpe tienen que entrar al
// motor repartidos en ~3 s. Si entraran de golpe desbordarían la cola de cada destino
// (3 s como máximo) y el panel avisaría «descartando vídeo» con la red sobrada.
func TestUnaRafagaSaleARitmoReal(t *testing.T) {
	h := newHarness()
	h.res.set("a", StatusLive, "va")
	h.run.setMode("a", "burst")
	cfg := testConfig("a")
	cfg.StallTimeout = 10 * time.Second
	if err := h.sup.Start(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	eventually(t, "recibir la primera ráfaga", func() bool {
		h.eng.mu.Lock()
		defer h.eng.mu.Unlock()
		return len(h.eng.vidAt) >= 90
	})
	h.sup.Stop()
	h.eng.mu.Lock()
	vids := append([]time.Time(nil), h.eng.vidAt...)
	h.eng.mu.Unlock()
	if len(vids) < 90 {
		t.Fatalf("llegaron %d frames de 90", len(vids))
	}
	// Solo la primera ráfaga: después la fuente se reabre y vuelve a soltar otra.
	if dur := vids[89].Sub(vids[0]); dur < 2700*time.Millisecond {
		t.Errorf("3 s de media entraron al motor en %s: no se repartieron a ritmo real", dur)
	}
}

// TestElCongelamientoSeMideEnLaLlegada: con el reparto a ritmo real, lo que sale va por
// detrás de lo que llega. Una fuente que suelta 3 s y se congela tiene que darse por
// congelada StallTimeout después de su último frame RECIBIDO, no después de que se acabe
// de repartir lo que tenía guardado.
func TestElCongelamientoSeMideEnLaLlegada(t *testing.T) {
	h := newHarness()
	h.res.set("a", StatusLive, "va")
	h.res.set("b", StatusLive, "vb")
	h.run.setMode("a", "burststall")
	cfg := testConfig("a", "b")
	cfg.StallTimeout = 500 * time.Millisecond
	inicio := time.Now()
	if err := h.sup.Start(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	eventually(t, "pasar a b", func() bool { return h.run.openCount("b") >= 1 })
	if d := time.Since(inicio); d > 2*time.Second {
		t.Errorf("cambió a los %s; con 3 s guardados y 500 ms de umbral debía cambiar a ~0,5 s", d)
	}
	h.sup.Stop()
}

// --- reels de espera y espera del audio ------------------------------------------------

// conReels prepara una carpeta con dos reels cortos que se turnan y la añade a cfg, con
// la espera del audio y el formato fijo.
func conReels(t *testing.T, h *harness, cfg *Config) {
	t.Helper()
	dir := t.TempDir()
	for _, n := range []string{"a.mp4", "b.mp4"} {
		p := filepath.Join(dir, n)
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		h.run.setMode(p, "eof")
	}
	cfg.Reels = &ReelsConfig{Dir: dir}
	cfg.Encode = &Encode{Fixed: true, KeyframeSeconds: 1}
	if cfg.Audio == nil {
		cfg.Audio = &AudioWait{ThresholdDB: -50, Min: 300 * time.Millisecond}
	}
}

func TestReelsHastaElAudio(t *testing.T) {
	h := newHarness()
	h.res.set("a", StatusOffline, "")
	// Suena desde el frame 100 (500 ms de entrada): el keyframe anterior es el 90 (450 ms).
	h.run.setLive("a", planDirecto{suenaDesde: 100})
	cfg := testConfig("a")
	cfg.StallTimeout = time.Second
	cfg.WaitLive = time.Minute
	cfg.Audio = &AudioWait{ThresholdDB: -50, Min: 300 * time.Millisecond, RecordAtAudio: true}
	conReels(t, h, &cfg)
	if err := h.sup.Start(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	defer h.sup.Stop()

	eventually(t, "reels sonando", func() bool {
		st := h.sup.Status()
		return st.State == StateReels && st.Reel != ""
	})
	h.eng.mu.Lock()
	opts := append([]relay.URLSessionOpts(nil), h.eng.opts...)
	h.eng.mu.Unlock()
	if len(opts) != 1 || opts[0] != (relay.URLSessionOpts{HoldForAudio: true, RecordAtAudio: true}) {
		t.Fatalf("StartURLSession = %+v; con reels la sesión se abre ya, reteniendo el audio", opts)
	}

	h.res.set("a", StatusLive, "va")
	eventually(t, "directo abierto esperando el audio", func() bool { return h.sup.Status().AwaitingAudio })
	if st := h.sup.Status(); st.Reel == "" {
		t.Errorf("mientras se espera el audio siguen los reels: %+v", st)
	}
	if !h.ev.has("url_source_live_found") || h.ev.has("url_source_on_air") {
		t.Errorf("tras reels, antes del audio: live_found sí y on_air no; hay %v", h.ev.kinds)
	}
	if n := directos(h.eng.copia()); n != 0 {
		t.Errorf("salieron %d frames del directo antes del audio", n)
	}

	eventually(t, "pasar al directo", func() bool {
		st := h.sup.Status()
		return h.eng.released() == 1 && st.State == StateLive && !st.AwaitingAudio && st.Reel == ""
	})
	eventually(t, "frames del directo", func() bool { return directos(h.eng.copia()) > 10 })
	if !h.ev.has("url_source_audio_start") {
		t.Errorf("falta url_source_audio_start: %v", h.ev.kinds)
	}
	if !h.ev.has("url_source_on_air") {
		t.Errorf("falta url_source_on_air al pasar al directo: %v", h.ev.kinds)
	}

	msgs := h.eng.copia()
	primero := -1
	for i, m := range msgs {
		if marca, ts, ok := origenFrame(m); ok && marca == 'L' {
			if !m.IsKeyframe || ts != 450 {
				t.Errorf("el primer frame del directo tiene ts de entrada %d (keyframe=%v); quería el keyframe de 450", ts, m.IsKeyframe)
			}
			primero = i
			break
		}
	}
	for _, m := range msgs[primero:] {
		if marca, _, ok := origenFrame(m); ok && marca == 'R' {
			t.Fatal("salió un reel después del directo")
		}
	}
	reels := 0
	for _, m := range msgs[:primero] {
		if marca, _, ok := origenFrame(m); ok && marca == 'R' {
			reels++
		}
	}
	if reels == 0 {
		t.Error("no salió ningún reel antes del directo")
	}
	if _, _, _, r := h.eng.counts(); r != 0 {
		t.Errorf("la línea de tiempo retrocedió %d veces", r)
	}
	h.sup.Stop()
	if n := h.eng.released(); n != 1 {
		t.Errorf("ReleaseAudio llamado %d veces, quería 1", n)
	}
}

func TestAudioMaxEspera(t *testing.T) {
	h := newHarness()
	h.res.set("a", StatusLive, "va")
	h.run.setLive("a", planDirecto{suenaDesde: -1})
	cfg := testConfig("a")
	cfg.StallTimeout = time.Second
	cfg.WaitLive = time.Minute
	cfg.Audio = &AudioWait{ThresholdDB: -50, Min: 300 * time.Millisecond, MaxWait: 400 * time.Millisecond}
	conReels(t, h, &cfg)
	if err := h.sup.Start(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	defer h.sup.Stop()
	eventually(t, "vencer la espera", func() bool { return h.ev.has("url_source_audio_timeout") && h.eng.released() == 1 })
	h.eng.mu.Lock()
	lib := h.eng.releaseAt
	h.eng.mu.Unlock()
	if d := lib.Sub(h.run.firstOpen("a")); d < 400*time.Millisecond {
		t.Errorf("ReleaseAudio a los %s de abrir el directo; quería tras MaxWait (400 ms)", d)
	}
	if h.ev.has("url_source_audio_start") {
		t.Error("en silencio no debe haber url_source_audio_start")
	}
	eventually(t, "frames del directo", func() bool { return directos(h.eng.copia()) > 10 })
	for _, m := range h.eng.copia() {
		if marca, _, ok := origenFrame(m); ok && marca == 'L' {
			if !m.IsKeyframe {
				t.Error("el directo debe empezar en un keyframe")
			}
			break
		}
	}
}

func TestSinReelsLosDestinosEsperanElAudio(t *testing.T) {
	h := newHarness()
	h.res.set("a", StatusLive, "va")
	h.run.setLive("a", planDirecto{suenaDesde: 100})
	cfg := testConfig("a")
	cfg.StallTimeout = time.Second
	cfg.Audio = &AudioWait{ThresholdDB: -50, Min: 300 * time.Millisecond}
	if err := h.sup.Start(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	defer h.sup.Stop()
	eventually(t, "detectar el audio", func() bool { return h.eng.released() == 1 })
	h.eng.mu.Lock()
	opts := append([]relay.URLSessionOpts(nil), h.eng.opts...)
	antes := directos(h.eng.msgs[:h.eng.msgsAlLib])
	h.eng.mu.Unlock()
	if len(opts) != 1 || opts[0] != (relay.URLSessionOpts{HoldForAudio: true}) {
		t.Errorf("StartURLSession = %+v; quería HoldForAudio", opts)
	}
	if antes == 0 {
		t.Error("sin reels el directo sale desde el principio, antes del audio")
	}
	if h.run.lastSpec("a").OnAudioLevel == nil {
		t.Error("con espera del audio hay que medir el nivel")
	}
	if !h.ev.has("url_source_audio_start") {
		t.Errorf("falta url_source_audio_start: %v", h.ev.kinds)
	}
}

func TestSinReelsNiEsperaComoHoy(t *testing.T) {
	h := newHarness()
	h.res.set("a", StatusLive, "va")
	if err := h.sup.Start(context.Background(), testConfig("a")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "al aire", func() bool { return h.sup.Status().State == StateLive })
	eventually(t, "frames", func() bool { _, _, n, _ := h.eng.counts(); return n > 5 })
	h.sup.Stop()
	if h.run.lastSpec("a").OnAudioLevel != nil {
		t.Error("sin reels ni espera no se mide el audio")
	}
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	if len(h.eng.opts) != 1 || h.eng.opts[0] != (relay.URLSessionOpts{}) {
		t.Errorf("StartURLSession = %+v; quería opciones vacías", h.eng.opts)
	}
	if h.eng.releases != 0 {
		t.Error("sin espera no se llama a ReleaseAudio")
	}
}

func TestDirectoCaeAntesDelAudio(t *testing.T) {
	t.Run("vuelve con audio", func(t *testing.T) {
		h := newHarness()
		h.res.set("a", StatusLive, "va")
		// Se cae en silencio a los 200 ms.
		h.run.setLive("a", planDirecto{suenaDesde: -1, cortaEn: 40})
		cfg := testConfig("a")
		cfg.StallTimeout = time.Second
		cfg.WaitLive = 300 * time.Millisecond
		cfg.EndGrace = 2 * time.Second
		conReels(t, h, &cfg)
		inicio := time.Now()
		if err := h.sup.Start(context.Background(), cfg); err != nil {
			t.Fatal(err)
		}
		defer h.sup.Stop()
		eventually(t, "abrir el directo", func() bool { return h.run.openCount("a") >= 1 })
		h.res.set("a", StatusOffline, "")
		eventually(t, "perder el directo", func() bool { return h.ev.has("url_source_lost") })
		// Pasado WaitLive la sesión sigue, con los reels.
		for time.Since(inicio) < cfg.WaitLive+300*time.Millisecond {
			time.Sleep(10 * time.Millisecond)
		}
		if st := h.sup.Status(); st.State != StateReels || st.Reel == "" || !h.sup.Running() {
			t.Fatalf("tras caerse antes del audio siguen los reels; estado = %+v", st)
		}
		if _, e, _, _ := h.eng.counts(); e != 0 {
			t.Fatal("la sesión se cerró antes de caída+EndGrace")
		}
		h.run.setLive("a", planDirecto{suenaDesde: 0})
		h.res.set("a", StatusLive, "va")
		eventually(t, "pasar al directo", func() bool {
			return h.eng.released() == 1 && h.sup.Status().State == StateLive
		})
		if h.ev.has("url_source_none_live") || h.ev.has("url_source_ended") {
			t.Errorf("la sesión no debía terminar: %v", h.ev.kinds)
		}
		if _, _, _, r := h.eng.counts(); r != 0 {
			t.Errorf("la línea de tiempo retrocedió %d veces", r)
		}
	})
	t.Run("sin regreso termina en caída+EndGrace", func(t *testing.T) {
		h := newHarness()
		h.res.set("a", StatusLive, "va")
		h.run.setLive("a", planDirecto{suenaDesde: -1, cortaEn: 40})
		cfg := testConfig("a")
		cfg.StallTimeout = time.Second
		cfg.WaitLive = 100 * time.Millisecond
		cfg.EndGrace = 600 * time.Millisecond
		conReels(t, h, &cfg)
		if err := h.sup.Start(context.Background(), cfg); err != nil {
			t.Fatal(err)
		}
		defer h.sup.Stop()
		eventually(t, "abrir el directo", func() bool { return h.run.openCount("a") >= 1 })
		h.res.set("a", StatusOffline, "")
		eventually(t, "cerrar la sesión", func() bool { _, e, _, _ := h.eng.counts(); return e == 1 })
		if d := h.ev.first("url_source_ended").Sub(h.ev.first("url_source_lost")); d < 550*time.Millisecond {
			t.Errorf("terminó %s después de la caída; quería EndGrace (600 ms)", d)
		}
	})
	// Un canal resuelto por /live que se cae antes del audio vuelve como otra emisión (otro
	// VideoID), o la da por terminada un rato: antes del audio nada de eso cierra la sesión
	// ni impide volver a ella.
	for _, caso := range []struct {
		nombre     string
		entreTanto LiveStatus
	}{
		{"vuelve con otro VideoID", StatusOffline},
		{"terminada un rato y vuelve con otro VideoID", StatusEnded},
	} {
		t.Run(caso.nombre, func(t *testing.T) {
			h := newHarness()
			h.res.set("a", StatusLive, "va")
			h.run.setLive("a", planDirecto{suenaDesde: -1, cortaEn: 40})
			cfg := testConfig("a")
			cfg.StallTimeout = time.Second
			cfg.WaitLive = time.Minute
			cfg.EndGrace = 2 * time.Second
			conReels(t, h, &cfg)
			if err := h.sup.Start(context.Background(), cfg); err != nil {
				t.Fatal(err)
			}
			defer h.sup.Stop()
			eventually(t, "abrir el directo", func() bool { return h.run.openCount("a") >= 1 })
			h.res.set("a", caso.entreTanto, "va")
			eventually(t, "perder el directo", func() bool { return h.ev.has("url_source_lost") })
			time.Sleep(200 * time.Millisecond) // varias consultas con la fuente así
			if !h.sup.Running() || h.sup.Status().State != StateReels {
				t.Fatalf("antes del audio la sesión sigue con los reels: %+v, eventos %v", h.sup.Status(), h.ev.kinds)
			}
			h.run.setLive("a", planDirecto{suenaDesde: 0})
			h.res.set("a", StatusLive, "otro")
			eventually(t, "pasar al directo nuevo", func() bool {
				return h.eng.released() == 1 && h.sup.Status().State == StateLive
			})
			if h.ev.has("url_source_ended") {
				t.Errorf("la sesión no debía terminar: %v", h.ev.kinds)
			}
			if st := h.sup.Status(); !st.Sources[0].Pinned || st.Sources[0].VideoID != "otro" {
				t.Errorf("tras el audio se fija la emisión que sonó: %+v", st.Sources[0])
			}
		})
	}
	t.Run("WaitLive más tardío manda", func(t *testing.T) {
		h := newHarness()
		h.res.set("a", StatusLive, "va")
		h.run.setLive("a", planDirecto{suenaDesde: -1, cortaEn: 40})
		cfg := testConfig("a")
		cfg.StallTimeout = time.Second
		cfg.WaitLive = 900 * time.Millisecond
		cfg.EndGrace = 100 * time.Millisecond
		conReels(t, h, &cfg)
		inicio := time.Now()
		if err := h.sup.Start(context.Background(), cfg); err != nil {
			t.Fatal(err)
		}
		defer h.sup.Stop()
		eventually(t, "abrir el directo", func() bool { return h.run.openCount("a") >= 1 })
		h.res.set("a", StatusOffline, "")
		eventually(t, "cerrar la sesión", func() bool { _, e, _, _ := h.eng.counts(); return e == 1 })
		if d := h.ev.first("url_source_ended").Sub(inicio); d < 850*time.Millisecond {
			t.Errorf("terminó a los %s; con reels quería al menos WaitLive (900 ms)", d)
		}
	})
}

// TestPrerollNoDisparaCongelamiento: tras el cambio, lo que sale va por detrás de lo que
// llega (el preroll guardado). Ni eso debe parecer un congelamiento ni la fuente debe
// quedar frenada mientras se reparte lo guardado.
func TestPrerollNoDisparaCongelamiento(t *testing.T) {
	h := newHarness()
	h.res.set("a", StatusLive, "va")
	h.run.setLive("a", planDirecto{suenaDesde: 40})
	cfg := testConfig("a")
	cfg.StallTimeout = 300 * time.Millisecond
	cfg.WaitLive = time.Minute
	// Preroll de ~1,35 s (desde el keyframe anterior hasta la detección): más que
	// StallTimeout y más mensajes de los que caben en la cola de siempre.
	cfg.Audio = &AudioWait{ThresholdDB: -50, Min: 1200 * time.Millisecond}
	conReels(t, h, &cfg)
	if err := h.sup.Start(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	defer h.sup.Stop()
	eventually(t, "pasar al directo", func() bool { return h.eng.released() == 1 })
	time.Sleep(2 * time.Second)
	if h.ev.has("url_source_lost") || h.run.openCount("a") != 1 {
		t.Errorf("el preroll disparó el congelamiento: eventos %v, aperturas %d", h.ev.kinds, h.run.openCount("a"))
	}
	// Sin la cola dimensionada la fuente se bloquea ~0,7 s; el margen cubre una CI lenta.
	if b := h.run.maxBloqueo(); b > cfg.StallTimeout {
		t.Errorf("la fuente quedó bloqueada %s mientras salía lo guardado", b)
	}
}

func TestStopDuranteLosReels(t *testing.T) {
	h := newHarness()
	h.res.set("a", StatusLive, "va")
	h.run.setLive("a", planDirecto{suenaDesde: -1})
	cfg := testConfig("a")
	cfg.StallTimeout = time.Second
	cfg.WaitLive = time.Minute
	conReels(t, h, &cfg)
	if err := h.sup.Start(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	eventually(t, "reels y directo esperando el audio", func() bool {
		st := h.sup.Status()
		return st.AwaitingAudio && st.Reel != ""
	})
	done := make(chan struct{})
	go func() { h.sup.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop no volvió en 2 s")
	}
	if _, e, _, _ := h.eng.counts(); e != 1 {
		t.Errorf("OnPublishEnd llamado %d veces, quería 1", e)
	}
	if total, waited := h.run.procesos(); total != waited {
		t.Errorf("procesos abiertos %d, recogidos %d", total, waited)
	}
	if st := h.sup.Status(); st.State != StateIdle || st.Reel != "" || st.AwaitingAudio {
		t.Errorf("tras Stop: %+v", st)
	}
}

func TestNormalizeConReelsCompletaElFormatoFijo(t *testing.T) {
	c := Config{MaxHeight: 720, Reels: &ReelsConfig{Dir: "x"}}.normalize()
	if e := c.Encode; e == nil || !e.Fixed || e.Kbps != 4500 || e.KeyframeSeconds != 2 {
		t.Errorf("Encode = %+v; quería Fixed, 4500 kbps y keyframe de 2 s", c.Encode)
	}
	if a := c.Audio; a == nil || a.ThresholdDB != DefaultAudioThresholdDB || a.Min != DefaultAudioMin || a.MaxWait != 0 {
		t.Errorf("Audio = %+v; quería los valores por defecto y MaxWait sin tocar", c.Audio)
	}
	c = Config{Reels: &ReelsConfig{Dir: "x"}, Encode: &Encode{Kbps: 3000, KeyframeSeconds: 4}}.normalize()
	if e := c.Encode; e.Kbps != 3000 || e.KeyframeSeconds != 4 || !e.Fixed {
		t.Errorf("Encode = %+v; los valores dados se respetan", e)
	}
}

func TestReelsCarpetaVaciaGrabaDesdeElAudio(t *testing.T) {
	h := newHarness()
	h.res.set("a", StatusLive, "va")
	h.run.setLive("a", planDirecto{suenaDesde: 0})
	cfg := testConfig("a")
	cfg.StallTimeout = time.Second
	cfg.Reels = &ReelsConfig{Dir: t.TempDir()}
	cfg.Audio = &AudioWait{ThresholdDB: -50, Min: 300 * time.Millisecond, RecordAtAudio: true}
	if err := h.sup.Start(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	defer h.sup.Stop()
	eventually(t, "detectar el audio", func() bool { return h.eng.released() == 1 })
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	if len(h.eng.opts) != 1 || h.eng.opts[0] != (relay.URLSessionOpts{HoldForAudio: true, RecordAtAudio: true}) {
		t.Errorf("StartURLSession = %+v; con reels activados la grabación espera al audio", h.eng.opts)
	}
}
