package pull

import (
	"context"
	"io"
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
// cierra.
type fakeRunner struct {
	mu    sync.Mutex
	modes map[string]string
	opens map[string]int
	specs map[string]OpenSpec // el último OpenSpec recibido, por "media:"+ruta (solo reels)
}

func newFakeRunner() *fakeRunner {
	return &fakeRunner{modes: map[string]string{}, opens: map[string]int{}, specs: map[string]OpenSpec{}}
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
	f.opens[media]++
	f.specs[media] = spec
	f.mu.Unlock()
	if mode == "" {
		mode = "ok"
	}
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		w := newFLVWriter(pw)
		if mode == "dead" { // abre y cierra sin dar nada: un HLS que ya terminó
			_ = pw.Close()
			return
		}
		if err := w.preamble(); err != nil {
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
	return pr, func() error { <-done; return nil }, nil
}

type fakeEngine struct {
	mu       sync.Mutex
	vidAt    []time.Time
	starts   int
	ends     int
	busy     bool
	msgs     []relay.Message
	lastVid  uint32
	retroces int
}

func (e *fakeEngine) ReleaseAudio() {}

func (e *fakeEngine) StartURLSession(relay.URLSessionOpts) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.busy {
		return relay.ErrSessionInProgress
	}
	e.starts++
	return nil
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
}

func (l *eventLog) add(_, kind, _ string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.kinds = append(l.kinds, kind)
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
