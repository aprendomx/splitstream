package relay

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// waitFor, videoKey y videoInter viven en sink_test.go.

type fakeStore struct {
	mu      sync.Mutex
	started int
	ended   int
	events  []EngineEvent
	nextID  int64

	lastWidth   int
	lastHeight  int
	lastBitrate int
}

func (f *fakeStore) StartSession(ctx context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started++
	f.nextID++
	return f.nextID, nil
}

func (f *fakeStore) FinishSession(ctx context.Context, id int64, w, h, b int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ended++
	f.lastWidth, f.lastHeight, f.lastBitrate = w, h, b
	return nil
}

func (f *fakeStore) LogEvent(ctx context.Context, e EngineEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, e)
	return nil
}

// storeLento retiene StartSession hasta que el test lo suelta. Es la única forma de
// ponerse DENTRO de la ventana en la que la sesión se está abriendo pero todavía no tiene
// id, que es donde vivía la carrera entre dos arranques simultáneos.
type storeLento struct {
	*fakeStore
	dentro chan struct{} // se cierra al entrar en StartSession
	soltar chan struct{} // el test lo cierra para dejar seguir
	unaVez sync.Once
}

func (s *storeLento) StartSession(ctx context.Context) (int64, error) {
	s.unaVez.Do(func() { close(s.dentro) })
	<-s.soltar
	return s.fakeStore.StartSession(ctx)
}

func TestEngineRejectsBadKey(t *testing.T) {
	st := &fakeStore{}
	e := NewEngine(EngineConfig{Hub: NewHub(nil), Store: st})
	bad := errors.New("clave incorrecta")
	e.SetValidator(func(app, key string) error {
		if app == "live" && key == "buena" {
			return nil
		}
		return bad
	})

	if err := e.OnPublishStart("live", "mala"); !errors.Is(err, bad) {
		t.Fatalf("OnPublishStart con clave mala = %v, quería el error del validador", err)
	}
	st.mu.Lock()
	started := st.started
	st.mu.Unlock()
	if started != 0 {
		t.Error("una clave rechazada no debe abrir sesión")
	}
}

func TestEngineOpensAndClosesSession(t *testing.T) {
	st := &fakeStore{}
	h := NewHub(nil)
	defer h.Close()
	e := NewEngine(EngineConfig{Hub: h, Store: st})
	e.SetValidator(func(string, string) error { return nil })

	if err := e.OnPublishStart("live", "ok"); err != nil {
		t.Fatalf("OnPublishStart: %v", err)
	}
	if e.SessionID() == 0 {
		t.Error("SessionID = 0 tras aceptar al publisher")
	}
	e.OnPublishEnd()

	st.mu.Lock()
	defer st.mu.Unlock()
	if st.started != 1 || st.ended != 1 {
		t.Errorf("sesiones: abiertas=%d cerradas=%d, quería 1 y 1", st.started, st.ended)
	}
}

// Dos teléfonos pulsando «Emitir» a la vez: el segundo tiene que ver el motor ocupado
// aunque el primero siga esperando a la base. Sin la bandera arrancando los dos pasaban la
// comprobación de sessionID y la base acababa con dos sesiones abiertas.
func TestEngineRejectsASecondStartWhileTheFirstIsStillOpening(t *testing.T) {
	st := &storeLento{fakeStore: &fakeStore{}, dentro: make(chan struct{}), soltar: make(chan struct{})}
	h := NewHub(nil)
	defer h.Close()
	e := NewEngine(EngineConfig{Hub: h, Store: st})
	e.SetValidator(func(string, string) error { return nil })

	hecho := make(chan error, 1)
	go func() { hecho <- e.StartLocalSession() }()

	select {
	case <-st.dentro:
	case <-time.After(5 * time.Second):
		t.Fatal("StartSession no llegó a ejecutarse")
	}

	if err := e.OnPublishStart("live", "ok"); !errors.Is(err, ErrSessionInProgress) {
		t.Errorf("el segundo arranque = %v, quería ErrSessionInProgress", err)
	}

	close(st.soltar)
	if err := <-hecho; err != nil {
		t.Fatalf("StartLocalSession: %v", err)
	}
	st.mu.Lock()
	abiertas := st.started
	st.mu.Unlock()
	if abiertas != 1 {
		t.Errorf("sesiones abiertas = %d, quería 1", abiertas)
	}
	e.OnPublishEnd()
}

func TestEngineForwardsMessagesToHub(t *testing.T) {
	st := &fakeStore{}
	h := NewHub(nil)
	defer h.Close()
	e := NewEngine(EngineConfig{Hub: h, Store: st})
	e.SetValidator(func(string, string) error { return nil })
	if err := e.OnPublishStart("live", "ok"); err != nil {
		t.Fatalf("OnPublishStart: %v", err)
	}

	pub := &fakePublisher{}
	s := NewSink(SinkConfig{ID: 1, Name: "X", Pub: pub})
	s.Start(context.Background(), h.Preamble())
	h.Add(s)
	waitFor(t, func() bool { return s.State() == StateLive }, "estado live")

	e.OnMessage(&Message{Kind: KindMeta, Payload: []byte{0xFF}})
	e.OnMessage(&Message{Kind: KindVideo, Payload: []byte{0x17, 0x00}, IsSeqHeader: true, IsKeyframe: true})
	e.OnMessage(&Message{Kind: KindAudio, Payload: []byte{0xAF, 0x00}, IsSeqHeader: true})
	e.OnMessage(videoKey(1000))

	waitFor(t, func() bool { return len(pub.snapshot()) >= 4 }, "el mensaje llegó al sink")
}

// El preámbulo de una transmisión no debe sobrevivir a la siguiente.
func TestEngineResetsPreambleBetweenSessions(t *testing.T) {
	st := &fakeStore{}
	h := NewHub(nil)
	defer h.Close()
	e := NewEngine(EngineConfig{Hub: h, Store: st})
	e.SetValidator(func(string, string) error { return nil })

	if err := e.OnPublishStart("live", "ok"); err != nil {
		t.Fatalf("OnPublishStart: %v", err)
	}
	e.OnMessage(&Message{Kind: KindMeta, Payload: []byte{0xFF}})
	e.OnPublishEnd()

	meta, _, _ := h.Preamble().Snapshot()
	if meta != nil {
		t.Error("el preámbulo debe vaciarse al terminar la sesión")
	}
}
func TestEngineWaitIdleReturnsImmediatelyWithNoSession(t *testing.T) {
	e := NewEngine(EngineConfig{Hub: NewHub(nil), Store: &fakeStore{}})

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	start := time.Now()
	if err := e.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle sin sesión = %v, quería nil", err)
	}
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Errorf("WaitIdle sin sesión tardó %v: debería retornar de inmediato", d)
	}
}

func TestEngineWaitIdleWaitsForSessionToClose(t *testing.T) {
	h := NewHub(nil)
	defer h.Close()
	e := NewEngine(EngineConfig{Hub: h, Store: &fakeStore{}})
	e.SetValidator(func(string, string) error { return nil })

	if err := e.OnPublishStart("live", "ok"); err != nil {
		t.Fatalf("OnPublishStart: %v", err)
	}

	// La sesión se cierra desde otra goroutine, como haría la de go-rtmp al cerrarse
	// el socket.
	go func() {
		time.Sleep(150 * time.Millisecond)
		e.OnPublishEnd()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	start := time.Now()
	if err := e.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle = %v, quería nil", err)
	}
	if d := time.Since(start); d < 100*time.Millisecond {
		t.Errorf("WaitIdle retornó en %v: no esperó a que la sesión cerrara", d)
	}
	if e.SessionID() != 0 {
		t.Error("WaitIdle retornó con una sesión todavía abierta")
	}
}

func TestEngineWaitIdleRespectsContext(t *testing.T) {
	h := NewHub(nil)
	defer h.Close()
	e := NewEngine(EngineConfig{Hub: h, Store: &fakeStore{}})
	e.SetValidator(func(string, string) error { return nil })

	if err := e.OnPublishStart("live", "ok"); err != nil {
		t.Fatalf("OnPublishStart: %v", err)
	}
	// La sesión NO se cierra: WaitIdle debe rendirse al vencer el contexto.

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := e.WaitIdle(ctx)
	elapsed := time.Since(start)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitIdle = %v, quería DeadlineExceeded", err)
	}
	if elapsed > 2*time.Second {
		t.Errorf("WaitIdle tardó %v en rendirse", elapsed)
	}
}

// Dos sesiones seguidas deben usar sinks distintos, con su propio timebase: si el sink
// sobreviviera, la segunda transmisión saldría con el timeline de la primera y su
// sequence header nunca llegaría al destino.
func TestEngineRestartsSinksBetweenSessions(t *testing.T) {
	h := NewHub(nil)
	defer h.Close()
	e := NewEngine(EngineConfig{Hub: h, Store: &fakeStore{}, BaseContext: context.Background()})
	e.SetValidator(func(string, string) error { return nil })

	var pubs []*fakePublisher
	var mu sync.Mutex
	e.SetSinkProvider(func(SinkRequest) ([]*Sink, error) {
		p := &fakePublisher{}
		mu.Lock()
		pubs = append(pubs, p)
		mu.Unlock()
		return []*Sink{NewSink(SinkConfig{ID: 1, Name: "dest", Pub: p})}, nil
	})

	publish := func(baseTS uint32) {
		if err := e.OnPublishStart("live", "ok"); err != nil {
			t.Fatalf("OnPublishStart: %v", err)
		}
		// El preámbulo lleva el timestamp del momento en que se manda, como haría un
		// encoder real, y no 0: con la cola de la fase 3 (Task 1), que acota por span de
		// timestamps encolados (spec §3.4), un preámbulo en ts=0 seguido del keyframe en
		// baseTS=600000 parece 600 s de cola acumulada y el keyframe se descarta antes de
		// que el sink llegue a verlo.
		e.OnMessage(&Message{Kind: KindMeta, Timestamp: baseTS, Payload: []byte{0xFF}})
		e.OnMessage(&Message{Kind: KindVideo, Timestamp: baseTS, Payload: []byte{0x17, 0x00}, IsSeqHeader: true, IsKeyframe: true})
		e.OnMessage(&Message{Kind: KindAudio, Timestamp: baseTS, Payload: []byte{0xAF, 0x00}, IsSeqHeader: true})
		e.OnMessage(videoKey(baseTS))
		e.OnMessage(videoInter(baseTS + 33))
	}

	// Primera sesión con timestamps altos, como una transmisión que lleva rato.
	publish(600000)
	mu.Lock()
	first := pubs[0]
	mu.Unlock()
	waitFor(t, func() bool { return len(first.snapshot()) >= 5 }, "la sesión 1 escribió")
	e.OnPublishEnd()

	// Segunda sesión: timestamps que arrancan de nuevo, como hace OBS.
	publish(0)
	mu.Lock()
	if len(pubs) != 2 {
		mu.Unlock()
		t.Fatalf("se crearon %d publishers, quería 2: el sink no se reinició entre sesiones", len(pubs))
	}
	second := pubs[1]
	mu.Unlock()

	waitFor(t, func() bool { return len(second.snapshot()) >= 5 }, "la sesión 2 escribió")

	got := second.snapshot()
	// El preámbulo debe reenviarse entero en la sesión nueva.
	if got[0].Kind != KindMeta || got[1].Kind != KindVideo || got[2].Kind != KindAudio {
		t.Errorf("la sesión 2 no reenvió el preámbulo: %v %v %v", got[0].Kind, got[1].Kind, got[2].Kind)
	}
	// Y el timeline debe arrancar en 0, no continuar el de la sesión anterior.
	if got[3].TS != 0 {
		t.Errorf("el primer frame de la sesión 2 salió con ts=%d, quería 0", got[3].TS)
	}
	e.OnPublishEnd()
}

func TestEngineRejectsSecondPublisher(t *testing.T) {
	h := NewHub(nil)
	defer h.Close()
	st := &fakeStore{}
	e := NewEngine(EngineConfig{Hub: h, Store: st, BaseContext: context.Background()})
	e.SetValidator(func(string, string) error { return nil })

	if err := e.OnPublishStart("live", "ok"); err != nil {
		t.Fatalf("primer publisher: %v", err)
	}
	if err := e.OnPublishStart("live", "ok"); !errors.Is(err, ErrSessionInProgress) {
		t.Fatalf("segundo publisher = %v, quería ErrSessionInProgress", err)
	}

	st.mu.Lock()
	started := st.started
	st.mu.Unlock()
	if started != 1 {
		t.Errorf("se abrieron %d sesiones, quería 1", started)
	}

	// Tras cerrar, se acepta uno nuevo.
	e.OnPublishEnd()
	if err := e.OnPublishStart("live", "ok"); err != nil {
		t.Errorf("tras cerrar la sesión debería aceptarse otro publisher: %v", err)
	}
	e.OnPublishEnd()
}

// La resolución sale del SPS del AVC sequence header, no del onMetaData (spec §3.8).
func TestEngineRecordsResolutionFromSPS(t *testing.T) {
	h := NewHub(nil)
	defer h.Close()
	st := &fakeStore{}
	e := NewEngine(EngineConfig{Hub: h, Store: st, BaseContext: context.Background()})
	e.SetValidator(func(string, string) error { return nil })

	if err := e.OnPublishStart("live", "ok"); err != nil {
		t.Fatalf("OnPublishStart: %v", err)
	}

	// AVC sequence header real de 640x360.
	seq := mustAVCSeqHeader()
	e.OnMessage(&Message{Kind: KindVideo, Payload: seq, IsSeqHeader: true, IsKeyframe: true})
	e.OnMessage(&Message{Kind: KindVideo, Timestamp: 0, Payload: make([]byte, 1000), IsKeyframe: true})
	e.OnMessage(&Message{Kind: KindVideo, Timestamp: 1000, Payload: make([]byte, 1000)})
	e.OnPublishEnd()

	st.mu.Lock()
	defer st.mu.Unlock()
	if st.lastWidth != 640 || st.lastHeight != 360 {
		t.Errorf("resolución = %dx%d, quería 640x360", st.lastWidth, st.lastHeight)
	}
	if st.lastBitrate <= 0 {
		t.Errorf("bitrate = %d, quería un valor medido positivo", st.lastBitrate)
	}
}

// Sin sequence header no se inventa una resolución: se cierra con ceros.
func TestEngineRecordsZeroResolutionWithoutSPS(t *testing.T) {
	h := NewHub(nil)
	defer h.Close()
	st := &fakeStore{}
	e := NewEngine(EngineConfig{Hub: h, Store: st, BaseContext: context.Background()})
	e.SetValidator(func(string, string) error { return nil })

	if err := e.OnPublishStart("live", "ok"); err != nil {
		t.Fatalf("OnPublishStart: %v", err)
	}
	e.OnMessage(&Message{Kind: KindVideo, Timestamp: 0, Payload: []byte{0x17, 0x01}, IsKeyframe: true})
	e.OnPublishEnd()

	st.mu.Lock()
	defer st.mu.Unlock()
	if st.lastWidth != 0 || st.lastHeight != 0 {
		t.Errorf("resolución = %dx%d, quería 0x0 sin sequence header", st.lastWidth, st.lastHeight)
	}
}

// mustAVCSeqHeader devuelve un AVC sequence header real de 640x360.
func mustAVCSeqHeader() []byte {
	sps := []byte{
		0x67, 0x64, 0x00, 0x1e, 0xac, 0xd9, 0x40, 0xa0, 0x2f, 0xf9, 0x61, 0x00,
		0x00, 0x03, 0x00, 0x01, 0x00, 0x00, 0x03, 0x00, 0x3c, 0x8f, 0x16, 0x2d, 0x96,
	}
	out := []byte{0x17, 0x00, 0, 0, 0, 0x01, sps[1], sps[2], sps[3], 0xFF, 0xE1}
	out = append(out, byte(len(sps)>>8), byte(len(sps)))
	return append(out, sps...)
}

// TestEngineSessionExposesTheLiveResolution: el motor conoce la resolución desde el primer
// sequence header, pero hasta ahora solo la escribía al CERRAR la sesión, así que la API
// devolvía null durante toda la emisión y el panel del spec §10 no podía pintarla.
//
// Detectado usando el producto contra YouTube: `GET /api/status` decía "resolución
// pendiente" durante siete minutos de directo a 720p.
func TestEngineSessionExposesTheLiveResolution(t *testing.T) {
	h := NewHub(nil)
	defer h.Close()
	e := NewEngine(EngineConfig{Hub: h, Store: &fakeStore{}, BaseContext: context.Background()})
	e.SetValidator(func(string, string) error { return nil })

	// Sin sesión, no hay nada que contar.
	if got := e.Session(); got.ID != 0 {
		t.Errorf("sin publisher, Session().ID = %d, quería 0", got.ID)
	}

	if err := e.OnPublishStart("live", "ok"); err != nil {
		t.Fatalf("OnPublishStart: %v", err)
	}

	// Nada más arrancar: hay sesión, pero la resolución todavía no se conoce.
	got := e.Session()
	if got.ID == 0 {
		t.Fatal("con publisher aceptado, Session().ID = 0")
	}
	if got.Width != 0 || got.Height != 0 {
		t.Errorf("antes del sequence header, resolución = %dx%d, quería 0x0", got.Width, got.Height)
	}
	if got.StartedAt.IsZero() {
		t.Error("falta StartedAt")
	}

	// Y en cuanto llega el sequence header, EN VIVO, sin esperar a cerrar.
	e.OnMessage(&Message{Kind: KindVideo, Payload: mustAVCSeqHeader(), IsSeqHeader: true, IsKeyframe: true})
	e.OnMessage(&Message{Kind: KindVideo, Timestamp: 0, Payload: make([]byte, 100000), IsKeyframe: true})

	got = e.Session()
	if got.Width != 640 || got.Height != 360 {
		t.Errorf("resolución en vivo = %dx%d, quería 640x360", got.Width, got.Height)
	}
	if got.BitrateBPS == 0 {
		t.Error("bitrate en vivo = 0, quería un valor medido")
	}
}

// TestEngineSessionMatchesWhatItPersists: el valor que se enseña en vivo y el que se
// guarda al cerrar tienen que salir del mismo cálculo, o el panel diría una cosa y el
// historial otra.
func TestEngineSessionMatchesWhatItPersists(t *testing.T) {
	h := NewHub(nil)
	defer h.Close()
	st := &fakeStore{}
	e := NewEngine(EngineConfig{Hub: h, Store: st, BaseContext: context.Background()})
	e.SetValidator(func(string, string) error { return nil })

	if err := e.OnPublishStart("live", "ok"); err != nil {
		t.Fatalf("OnPublishStart: %v", err)
	}
	e.OnMessage(&Message{Kind: KindVideo, Payload: mustAVCSeqHeader(), IsSeqHeader: true, IsKeyframe: true})
	e.OnMessage(&Message{Kind: KindVideo, Timestamp: 0, Payload: make([]byte, 100000), IsKeyframe: true})

	vivo := e.Session()
	e.OnPublishEnd()

	st.mu.Lock()
	defer st.mu.Unlock()
	if vivo.Width != st.lastWidth || vivo.Height != st.lastHeight {
		t.Errorf("en vivo %dx%d, persistido %dx%d",
			vivo.Width, vivo.Height, st.lastWidth, st.lastHeight)
	}
}

// TestEngineSessionResetsBetweenSessions: un Stop→Start en OBS es la acción más común, y
// la resolución de la transmisión anterior no puede quedarse pegada.
func TestEngineSessionResetsBetweenSessions(t *testing.T) {
	h := NewHub(nil)
	defer h.Close()
	e := NewEngine(EngineConfig{Hub: h, Store: &fakeStore{}, BaseContext: context.Background()})
	e.SetValidator(func(string, string) error { return nil })

	if err := e.OnPublishStart("live", "ok"); err != nil {
		t.Fatalf("primer OnPublishStart: %v", err)
	}
	e.OnMessage(&Message{Kind: KindVideo, Payload: mustAVCSeqHeader(), IsSeqHeader: true, IsKeyframe: true})
	if e.Session().Width != 640 {
		t.Fatal("la primera sesión no detectó la resolución")
	}
	e.OnPublishEnd()

	if got := e.Session(); got.ID != 0 {
		t.Errorf("tras cerrar, Session().ID = %d, quería 0", got.ID)
	}

	if err := e.OnPublishStart("live", "ok"); err != nil {
		t.Fatalf("segundo OnPublishStart: %v", err)
	}
	got := e.Session()
	if got.Width != 0 || got.Height != 0 {
		t.Errorf("la segunda sesión arrancó con %dx%d pegado de la primera", got.Width, got.Height)
	}
	if got.BitrateBPS != 0 {
		t.Errorf("la segunda sesión arrancó con bitrate %d pegado de la primera", got.BitrateBPS)
	}
}

// TestEngineAddSinkStartsIt es el test del fallo que encontró la prueba con Facebook: la
// API añadía el sink al hub sin arrancarlo, así que el destino se quedaba en `idle`,
// acumulaba mensajes, los descartaba por desbordar la cola y no conectaba jamás. Desde
// fuera parecía "degradado", que es justo la pista equivocada.
//
// Hub.Add solo registra; arrancar es responsabilidad de quien tiene el contexto de vida y
// el preámbulo, y eso es el motor.
func TestEngineAddSinkStartsIt(t *testing.T) {
	h := NewHub(nil)
	defer h.Close()
	e := NewEngine(EngineConfig{Hub: h, Store: &fakeStore{}, BaseContext: context.Background()})
	e.SetValidator(func(string, string) error { return nil })
	e.SetSinkProvider(func(SinkRequest) ([]*Sink, error) { return nil, nil })

	if err := e.OnPublishStart("live", "ok"); err != nil {
		t.Fatalf("OnPublishStart: %v", err)
	}
	// Preámbulo mínimo para que el sink tenga qué reenviar al conectar.
	e.OnMessage(&Message{Kind: KindMeta, Payload: []byte{0xFF}})
	e.OnMessage(&Message{Kind: KindVideo, Payload: mustAVCSeqHeader(), IsSeqHeader: true, IsKeyframe: true})

	pub := &fakePublisher{}
	s := NewSink(SinkConfig{ID: 42, Name: "en caliente", Pub: pub})
	e.AddSink(s)

	waitFor(t, func() bool { return s.State() == StateLive }, "el sink añadido en caliente llega a live")

	if h.Len() != 1 {
		t.Errorf("sinks en el hub = %d, quería 1", h.Len())
	}

	// Y recibe lo que se publique a partir de ahora, sin descartar.
	e.OnMessage(&Message{Kind: KindVideo, Timestamp: 1000, Payload: []byte{0x17, 0x01}, IsKeyframe: true})
	waitFor(t, func() bool { return len(pub.snapshot()) > 0 }, "el sink recibe media")

	if got := s.Dropped(); got != 0 {
		t.Errorf("descartes = %d, quería 0: un sink arrancado no debe acumular y tirar", got)
	}
}

// TestEngineAddSinkSurvivesTheRequestThatCreatedIt: el sink NO puede heredar el contexto de
// la petición HTTP que lo creó, o moriría en cuanto esa petición termine. Debe vivir con el
// contexto del proceso.
func TestEngineAddSinkSurvivesTheRequestThatCreatedIt(t *testing.T) {
	h := NewHub(nil)
	defer h.Close()
	e := NewEngine(EngineConfig{Hub: h, Store: &fakeStore{}, BaseContext: context.Background()})
	e.SetValidator(func(string, string) error { return nil })
	e.SetSinkProvider(func(SinkRequest) ([]*Sink, error) { return nil, nil })

	if err := e.OnPublishStart("live", "ok"); err != nil {
		t.Fatalf("OnPublishStart: %v", err)
	}

	// Un contexto de petición que se cancela justo después de añadir, como haría un
	// handler HTTP al devolver la respuesta.
	peticion, cancelarPeticion := context.WithCancel(context.Background())
	s := NewSink(SinkConfig{ID: 42, Name: "en caliente", Pub: &fakePublisher{}})
	e.AddSink(s)
	cancelarPeticion()
	_ = peticion

	waitFor(t, func() bool { return s.State() == StateLive }, "sigue live tras acabar la petición")
	time.Sleep(100 * time.Millisecond)
	if got := s.State(); got != StateLive {
		t.Errorf("estado = %v tras acabar la petición, quería live", got)
	}
}

// TestEngineRemoveSinkStopsIt: apagar o borrar un destino en caliente tiene que cerrar su
// conexión, no solo quitarlo del reparto.
func TestEngineRemoveSinkStopsIt(t *testing.T) {
	h := NewHub(nil)
	defer h.Close()
	e := NewEngine(EngineConfig{Hub: h, Store: &fakeStore{}, BaseContext: context.Background()})
	e.SetValidator(func(string, string) error { return nil })
	e.SetSinkProvider(func(SinkRequest) ([]*Sink, error) { return nil, nil })

	if err := e.OnPublishStart("live", "ok"); err != nil {
		t.Fatalf("OnPublishStart: %v", err)
	}
	pub := &fakePublisher{}
	s := NewSink(SinkConfig{ID: 42, Name: "en caliente", Pub: pub})
	e.AddSink(s)
	waitFor(t, func() bool { return s.State() == StateLive }, "live antes de quitarlo")

	e.RemoveSink(42)

	if h.Len() != 0 {
		t.Errorf("sinks en el hub = %d, quería 0", h.Len())
	}
	pub.mu.Lock()
	closes := pub.closes
	pub.mu.Unlock()
	if closes == 0 {
		t.Error("quitar un destino debe cerrar su Publisher")
	}
}

// El provider recibe el id de la sesión que arranca: la grabación necesita saber a qué
// sesión pertenece cada archivo, y el motor es el único que lo sabe en ese momento.
func TestEngineSinkProviderReceivesTheSessionID(t *testing.T) {
	st := &fakeStore{}
	hub := NewHub(nil)
	defer hub.Close()
	e := NewEngine(EngineConfig{Hub: hub, Store: st})
	e.SetValidator(func(string, string) error { return nil })

	var recibido int64
	e.SetSinkProvider(func(r SinkRequest) ([]*Sink, error) {
		recibido = r.SessionID
		return nil, nil
	})
	if err := e.OnPublishStart("live", "k"); err != nil {
		t.Fatalf("OnPublishStart: %v", err)
	}
	defer e.OnPublishEnd()

	if recibido == 0 || recibido != e.SessionID() {
		t.Errorf("el provider recibió %d, la sesión es %d", recibido, e.SessionID())
	}
}

func TestRecorderSinkIDIsNegative(t *testing.T) {
	if RecorderSinkID >= 0 {
		t.Fatalf("RecorderSinkID = %d: debe ser negativo para no chocar con AUTOINCREMENT", RecorderSinkID)
	}
}

// La cámara del navegador no pasa por el validador: quien llega ya se autenticó con la
// cookie del panel, y la clave de ingesta es cosa de RTMP (spec cámara §4). Todo lo
// demás —sesión en el store, sinks, evento, cierre— es idéntico a OBS.
func TestEngineStartLocalSessionSkipsTheValidator(t *testing.T) {
	st := &fakeStore{}
	h := NewHub(nil)
	defer h.Close()
	e := NewEngine(EngineConfig{Hub: h, Store: st})
	e.SetValidator(func(string, string) error { return errors.New("nadie pasa por aquí") })
	var provisto int64
	e.SetSinkProvider(func(r SinkRequest) ([]*Sink, error) { provisto = r.SessionID; return nil, nil })

	if err := e.StartLocalSession(); err != nil {
		t.Fatalf("StartLocalSession: %v", err)
	}
	ses := e.Session()
	if ses.ID == 0 || ses.Source != SourceBrowser {
		t.Fatalf("Session() = %+v, quería una sesión con Source browser", ses)
	}
	if provisto != ses.ID {
		t.Errorf("el proveedor de sinks recibió la sesión %d, quería %d", provisto, ses.ID)
	}
	st.mu.Lock()
	eventos := append([]EngineEvent(nil), st.events...)
	st.mu.Unlock()
	if len(eventos) != 1 || eventos[0].Kind != "publisher_connected" {
		t.Errorf("eventos = %+v, quería solo publisher_connected", eventos)
	}

	e.OnPublishEnd()
	if e.SessionID() != 0 {
		t.Error("OnPublishEnd no cerró la sesión local")
	}
	st.mu.Lock()
	ended := st.ended
	st.mu.Unlock()
	if ended != 1 {
		t.Errorf("FinishSession se llamó %d veces, quería 1", ended)
	}
}

// OBS y la cámara comparten el motor: una excluye a la otra, en los dos sentidos, y al
// cerrar la que estaba la otra vuelve a poder entrar.
func TestEngineLocalAndRTMPSessionsExcludeEachOther(t *testing.T) {
	st := &fakeStore{}
	h := NewHub(nil)
	defer h.Close()
	e := NewEngine(EngineConfig{Hub: h, Store: st})
	e.SetValidator(func(string, string) error { return nil })

	if err := e.StartLocalSession(); err != nil {
		t.Fatalf("StartLocalSession: %v", err)
	}
	if err := e.OnPublishStart("live", "ok"); !errors.Is(err, ErrSessionInProgress) {
		t.Errorf("OnPublishStart con la cámara en el aire = %v, quería ErrSessionInProgress", err)
	}
	e.OnPublishEnd()

	if err := e.OnPublishStart("live", "ok"); err != nil {
		t.Fatalf("OnPublishStart tras cerrar la local: %v", err)
	}
	if got := e.Session().Source; got != SourceRTMP {
		t.Errorf("Source = %q, quería %q", got, SourceRTMP)
	}
	if err := e.StartLocalSession(); !errors.Is(err, ErrSessionInProgress) {
		t.Errorf("StartLocalSession con OBS en el aire = %v, quería ErrSessionInProgress", err)
	}
	e.OnPublishEnd()

	if err := e.StartLocalSession(); err != nil {
		t.Fatalf("StartLocalSession tras cerrar la RTMP: %v", err)
	}
	e.OnPublishEnd()
}

// peticionesFalsas anota cada SinkRequest que el motor le hace al provider y devuelve un
// sink por llamada, para poder ver qué se añadió al hub.
type peticionesFalsas struct {
	mu   sync.Mutex
	reqs []SinkRequest
}

func (p *peticionesFalsas) provider(r SinkRequest) ([]*Sink, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reqs = append(p.reqs, r)
	return []*Sink{NewSink(SinkConfig{ID: int64(100 + len(p.reqs)), Name: "d", Pub: &fakePublisher{}})}, nil
}

func (p *peticionesFalsas) fases() []SinkPhase {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []SinkPhase
	for _, r := range p.reqs {
		out = append(out, r.Phase)
	}
	return out
}

func motorConPeticiones(t *testing.T) (*Engine, *peticionesFalsas, *fakeStore) {
	t.Helper()
	st := &fakeStore{}
	h := NewHub(nil)
	t.Cleanup(h.Close)
	e := NewEngine(EngineConfig{Hub: h, Store: st, BaseContext: context.Background()})
	e.SetValidator(func(string, string) error { return nil })
	p := &peticionesFalsas{}
	e.SetSinkProvider(p.provider)
	return e, p, st
}

func TestSesionURLConEsperaDeAudio(t *testing.T) {
	e, p, st := motorConPeticiones(t)

	if err := e.StartURLSession(URLSessionOpts{HoldForAudio: true, RecordAtAudio: true}); err != nil {
		t.Fatalf("StartURLSession: %v", err)
	}
	defer e.OnPublishEnd()

	if got := p.fases(); len(got) != 1 || got[0] != PhaseBeforeAudio {
		t.Fatalf("fases tras arrancar = %v, quería [PhaseBeforeAudio]", got)
	}
	p.mu.Lock()
	primera := p.reqs[0]
	p.mu.Unlock()
	if !primera.RecordAtAudio || primera.SessionID != e.SessionID() {
		t.Errorf("petición = %+v", primera)
	}
	if ses := e.Session(); !ses.AudioPending || !ses.RecordAtAudio {
		t.Fatalf("Session() = %+v, quería AudioPending y RecordAtAudio", ses)
	}

	e.ReleaseAudio()
	if got := p.fases(); len(got) != 2 || got[1] != PhaseAtAudio {
		t.Fatalf("fases tras liberar = %v, quería [BeforeAudio AtAudio]", got)
	}
	if ses := e.Session(); ses.AudioPending {
		t.Error("AudioPending sigue puesto tras ReleaseAudio")
	}
	if n := len(e.Snapshot()); n != 2 {
		t.Errorf("sinks en el hub = %d, quería 2", n)
	}
	st.mu.Lock()
	var eventos int
	for _, ev := range st.events {
		if ev.Kind == "audio_release" {
			eventos++
		}
	}
	st.mu.Unlock()
	if eventos != 1 {
		t.Errorf("eventos audio_release = %d, quería 1", eventos)
	}

	e.ReleaseAudio()
	if got := p.fases(); len(got) != 2 {
		t.Errorf("el segundo ReleaseAudio pidió sinks: %v", got)
	}
}

func TestSesionSinEsperaPideTodo(t *testing.T) {
	e, p, _ := motorConPeticiones(t)

	if err := e.StartLocalSession(); err != nil {
		t.Fatal(err)
	}
	e.ReleaseAudio()
	e.OnPublishEnd()
	if err := e.OnPublishStart("live", "k"); err != nil {
		t.Fatal(err)
	}
	e.OnPublishEnd()
	if err := e.StartURLSession(URLSessionOpts{}); err != nil {
		t.Fatal(err)
	}
	if e.Session().AudioPending {
		t.Error("AudioPending sin HoldForAudio")
	}
	e.ReleaseAudio()
	e.OnPublishEnd()

	got := p.fases()
	if len(got) != 3 {
		t.Fatalf("fases = %v, quería 3 peticiones", got)
	}
	for _, f := range got {
		if f != PhaseAll {
			t.Errorf("fases = %v, todas debían ser PhaseAll", got)
		}
	}
}

// Un ReleaseAudio que llega cuando la sesión ya terminó no debe añadir nada, ni siquiera
// si el provider tarda y la sesión acaba mientras construye los sinks.
func TestReleaseAudioTrasFinDeSesionNoAnade(t *testing.T) {
	e, _, _ := motorConPeticiones(t)
	var descartado *Sink
	entra := make(chan struct{})
	sigue := make(chan struct{})
	e.SetSinkProvider(func(r SinkRequest) ([]*Sink, error) {
		if r.Phase == PhaseAtAudio {
			close(entra)
			<-sigue
		}
		descartado = NewSink(SinkConfig{ID: 7, Name: "d", Pub: &fakePublisher{}})
		return []*Sink{descartado}, nil
	})

	if err := e.StartURLSession(URLSessionOpts{HoldForAudio: true}); err != nil {
		t.Fatal(err)
	}
	hecho := make(chan struct{})
	go func() { e.ReleaseAudio(); close(hecho) }()
	<-entra
	e.OnPublishEnd()
	close(sigue)
	<-hecho

	if n := len(e.Snapshot()); n != 0 {
		t.Errorf("sinks en el hub tras terminar la sesión = %d, quería 0", n)
	}
	select {
	case <-descartado.quit:
	default:
		t.Error("el sink descartado no se paró")
	}
	e.ReleaseAudio() // sin sesión: no hace nada ni se cuelga
}

// publisherAtascado se queda en Connect hasta que el test lo suelta, sin atender al
// contexto: simula un sink viejo cuyo Stop tarda (una escritura RTMP colgada).
type publisherAtascado struct {
	fakePublisher
	suelta chan struct{}
	// entro se cierra al entrar en Connect: el sink ya está atascado dentro.
	entro     chan struct{}
	entroOnce sync.Once
}

func (p *publisherAtascado) Connect(ctx context.Context) error {
	p.entroOnce.Do(func() { close(p.entro) })
	<-p.suelta
	return p.fakePublisher.Connect(ctx)
}

// Con un destino del mismo id aún parándose, ReleaseAudio espera en hub.Add, pero eso no
// puede congelar al motor: OnMessage y Session() siguen respondiendo.
func TestReleaseAudioNoRetieneElMutexConUnStopLento(t *testing.T) {
	e, _, _ := motorConPeticiones(t)
	viejo := &publisherAtascado{suelta: make(chan struct{}), entro: make(chan struct{})}
	e.SetSinkProvider(func(r SinkRequest) ([]*Sink, error) {
		if r.Phase == PhaseBeforeAudio {
			return []*Sink{NewSink(SinkConfig{ID: 9, Name: "viejo", Pub: viejo})}, nil
		}
		return []*Sink{NewSink(SinkConfig{ID: 9, Name: "nuevo", Pub: &fakePublisher{}})}, nil
	})
	if err := e.StartURLSession(URLSessionOpts{HoldForAudio: true}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(e.Snapshot()) == 1 }, "el sink viejo en el hub")

	// El sink viejo ya está dentro de Connect: el Stop de hub.Add no puede terminar hasta
	// que se suelte.
	select {
	case <-viejo.entro:
	case <-time.After(2 * time.Second):
		t.Fatal("el sink viejo no llegó a Connect")
	}
	hecho := make(chan struct{})
	go func() { e.ReleaseAudio(); close(hecho) }()

	vivo := make(chan struct{})
	go func() {
		e.OnMessage(&Message{Kind: KindAudio, Payload: []byte{0xAF, 0x01}})
		_ = e.Session()
		close(vivo)
	}()
	select {
	case <-vivo:
	case <-time.After(2 * time.Second):
		t.Fatal("OnMessage/Session() bloqueados mientras ReleaseAudio esperaba un Stop lento")
	}
	select {
	case <-hecho:
		t.Fatal("ReleaseAudio terminó antes de soltar el Stop: la prueba no ejerce el caso")
	default:
	}

	close(viejo.suelta)
	<-hecho
	e.OnPublishEnd()
}
