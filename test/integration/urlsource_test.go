//go:build integration

package integration

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aprendomx/splitstream/internal/crypto"
	"github.com/aprendomx/splitstream/internal/pull"
	"github.com/aprendomx/splitstream/internal/relay"
	"github.com/aprendomx/splitstream/internal/rtmpio"
	"github.com/aprendomx/splitstream/internal/sinks"
	"github.com/aprendomx/splitstream/internal/store"
)

// hlsResolver resuelve a HLS locales y da por terminada cada fuente en cuanto ffmpeg la
// abrió una vez, que es lo que YouTube contesta cuando un directo acaba.
type hlsResolver struct {
	mu     sync.Mutex
	urls   map[string]string
	opened map[string]bool
}

func (r *hlsResolver) Resolve(_ context.Context, raw, _ string, _ int) (pull.Resolved, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.opened[raw] {
		return pull.Resolved{Status: pull.StatusEnded, VideoID: raw}, nil
	}
	return pull.Resolved{Status: pull.StatusLive, VideoID: raw, MediaURL: r.urls[raw]}, nil
}

// TestURLSourceFailoverEndToEnd: la fuente principal (640x360) termina y entra la de
// respaldo (1280x720) dentro de la MISMA sesión. La grabación, que es un destino como
// cualquier otro, tiene que salir en un solo archivo que ffmpeg decodifica de punta a
// punta sin errores, con la duración de las dos fuentes sumadas y la resolución nueva
// tras el cambio.
func TestURLSourceFailoverEndToEnd(t *testing.T) {
	requireTool(t, "ffmpeg")
	requireTool(t, "ffprobe")
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	// 1. Dos HLS de prueba, distintos en tamaño y tono.
	dir := t.TempDir()
	genHLS(t, ctx, filepath.Join(dir, "a"), "640x360", 440, 6)
	genHLS(t, ctx, filepath.Join(dir, "b"), "1280x720", 880, 8)
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()

	// 2. Motor con la grabación como único destino.
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { time.Sleep(300 * time.Millisecond); db.Close() }()
	cipher := testCipher(t)
	if err := db.Bootstrap(ctx, cipher); err != nil {
		t.Fatal(err)
	}
	on, seg := true, 0
	if _, err := db.UpdateRecordingSettings(ctx, store.RecordingSettingsPatch{Enabled: &on, SegmentMin: &seg}); err != nil {
		t.Fatal(err)
	}
	recDir := t.TempDir()
	factory := sinks.NewFactory(db, cipher, nil)
	factory.SetRecordingsDir(recDir)
	hub := relay.NewHub(nil)
	defer hub.Close()
	engine := relay.NewEngine(relay.EngineConfig{Hub: hub, Store: adapter{db}})
	engine.SetSinkProvider(func(req relay.SinkRequest) ([]*relay.Sink, error) {
		sessionID := req.SessionID
		rec, err := factory.BuildRecorder(ctx, sessionID)
		if err != nil || rec == nil {
			t.Errorf("BuildRecorder: %v", err)
			return nil, err
		}
		return []*relay.Sink{rec}, nil
	})

	// 3. Supervisor con el ffmpeg de verdad.
	res := &hlsResolver{
		urls:   map[string]string{"a": srv.URL + "/a/index.m3u8", "b": srv.URL + "/b/index.m3u8"},
		opened: map[string]bool{},
	}
	var mu sync.Mutex
	var eventos []string
	sup := pull.New(pull.Deps{
		Engine:   engine,
		Resolver: res,
		Runner:   openMarker{inner: pull.FFmpeg{}, res: res},
		Events: func(level, kind, msg string) {
			mu.Lock()
			eventos = append(eventos, kind+": "+msg)
			mu.Unlock()
		},
	})
	err = sup.Start(ctx, pull.Config{
		Sources:      []pull.Source{{Name: "principal", URL: "a"}, {Name: "respaldo", URL: "b"}},
		StallTimeout: 5 * time.Second, EndGrace: time.Minute, PollInterval: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}

	fin := time.Now().Add(60 * time.Second)
	for sup.Running() && time.Now().Before(fin) {
		time.Sleep(100 * time.Millisecond)
	}
	if sup.Running() {
		sup.Stop()
		t.Fatalf("la sesión no terminó sola; eventos: %v", eventos)
	}
	mu.Lock()
	t.Logf("eventos:\n  %s", strings.Join(eventos, "\n  "))
	mu.Unlock()
	for _, quiero := range []string{"url_source_failover: cambio a respaldo", "url_source_ended"} {
		if !strings.Contains(strings.Join(eventos, "\n"), quiero) {
			t.Errorf("falta el evento %q", quiero)
		}
	}
	for engine.SessionID() != 0 && time.Now().Before(fin) {
		time.Sleep(50 * time.Millisecond)
	}

	// 4. Una sola sesión, una sola grabación.
	grabaciones, err := db.ListRecordings(ctx, 0, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(grabaciones) != 1 {
		t.Fatalf("grabaciones = %d, quería 1: el cambio de fuente no debe abrir otra sesión", len(grabaciones))
	}
	archivo := filepath.Join(recDir, filepath.FromSlash(grabaciones[0].Path))

	dur := ffprobeDuration(t, ctx, archivo)
	if dur < 12.5 || dur > 15.5 {
		t.Errorf("duración = %.2f s, quería ~14 (6 + 8)", dur)
	}
	// Decodificar entero: un timestamp que retrocede o un sequence header mal reenviado
	// salen aquí como errores del decodificador.
	out, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-i", archivo, "-f", "null", "-").CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "" {
		t.Errorf("la grabación no decodifica limpia: %v\n%s", err, out)
	}
	// Tras el cambio, el video es el del respaldo.
	tail, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", "v:0",
		"-read_intervals", "11%+1", "-show_entries", "frame=width,height", "-of", "csv=p=0", archivo).Output()
	if err != nil {
		t.Fatalf("ffprobe frames: %v", err)
	}
	if !strings.Contains(string(tail), "1280,720") {
		t.Errorf("tras el cambio quería frames de 1280x720:\n%s", firstLines(string(tail), 5))
	}
}

// TestURLSourceTranscodeEndToEnd: lo mismo que el anterior, pero recodificando. La
// principal (640x360) y el respaldo (1280x720) tienen que salir en una sola grabación a la
// MISMA resolución —el respaldo se reduce a la altura máxima— y con un fotograma clave
// cada 2 s de principio a fin, aunque las fuentes traigan otros.
func TestURLSourceTranscodeEndToEnd(t *testing.T) {
	requireTool(t, "ffmpeg")
	requireTool(t, "ffprobe")
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	// 1. Dos HLS de prueba, distintos en tamaño y tono.
	dir := t.TempDir()
	genHLS(t, ctx, filepath.Join(dir, "a"), "640x360", 440, 6)
	genHLS(t, ctx, filepath.Join(dir, "b"), "1280x720", 880, 8)
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()

	// 2. Motor con la grabación como único destino.
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { time.Sleep(300 * time.Millisecond); db.Close() }()
	cipher := testCipher(t)
	if err := db.Bootstrap(ctx, cipher); err != nil {
		t.Fatal(err)
	}
	on, seg := true, 0
	if _, err := db.UpdateRecordingSettings(ctx, store.RecordingSettingsPatch{Enabled: &on, SegmentMin: &seg}); err != nil {
		t.Fatal(err)
	}
	recDir := t.TempDir()
	factory := sinks.NewFactory(db, cipher, nil)
	factory.SetRecordingsDir(recDir)
	hub := relay.NewHub(nil)
	defer hub.Close()
	engine := relay.NewEngine(relay.EngineConfig{Hub: hub, Store: adapter{db}})
	engine.SetSinkProvider(func(req relay.SinkRequest) ([]*relay.Sink, error) {
		sessionID := req.SessionID
		rec, err := factory.BuildRecorder(ctx, sessionID)
		if err != nil || rec == nil {
			t.Errorf("BuildRecorder: %v", err)
			return nil, err
		}
		return []*relay.Sink{rec}, nil
	})

	// 3. Supervisor con el ffmpeg de verdad.
	res := &hlsResolver{
		urls:   map[string]string{"a": srv.URL + "/a/index.m3u8", "b": srv.URL + "/b/index.m3u8"},
		opened: map[string]bool{},
	}
	var mu sync.Mutex
	var eventos []string
	sup := pull.New(pull.Deps{
		Engine:   engine,
		Resolver: res,
		Runner:   openMarker{inner: pull.FFmpeg{Encoder: "libx264"}, res: res},
		Events: func(level, kind, msg string) {
			mu.Lock()
			eventos = append(eventos, kind+": "+msg)
			mu.Unlock()
		},
	})
	err = sup.Start(ctx, pull.Config{
		Sources:      []pull.Source{{Name: "principal", URL: "a"}, {Name: "respaldo", URL: "b"}},
		StallTimeout: 5 * time.Second, EndGrace: time.Minute, PollInterval: 5 * time.Second,
		Encode: &pull.Encode{Kbps: 1500, KeyframeSeconds: 2, MaxHeight: 360},
	})
	if err != nil {
		t.Fatal(err)
	}

	fin := time.Now().Add(60 * time.Second)
	for sup.Running() && time.Now().Before(fin) {
		time.Sleep(100 * time.Millisecond)
	}
	if sup.Running() {
		sup.Stop()
		t.Fatalf("la sesión no terminó sola; eventos: %v", eventos)
	}
	mu.Lock()
	t.Logf("eventos:\n  %s", strings.Join(eventos, "\n  "))
	mu.Unlock()
	for _, quiero := range []string{"url_source_failover: cambio a respaldo", "url_source_ended"} {
		if !strings.Contains(strings.Join(eventos, "\n"), quiero) {
			t.Errorf("falta el evento %q", quiero)
		}
	}
	for engine.SessionID() != 0 && time.Now().Before(fin) {
		time.Sleep(50 * time.Millisecond)
	}

	// 4. Una sola sesión, una sola grabación.
	grabaciones, err := db.ListRecordings(ctx, 0, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(grabaciones) != 1 {
		t.Fatalf("grabaciones = %d, quería 1: el cambio de fuente no debe abrir otra sesión", len(grabaciones))
	}
	archivo := filepath.Join(recDir, filepath.FromSlash(grabaciones[0].Path))

	dur := ffprobeDuration(t, ctx, archivo)
	if dur < 12.5 || dur > 15.5 {
		t.Errorf("duración = %.2f s, quería ~14 (6 + 8)", dur)
	}
	// Decodificar entero: un timestamp que retrocede o un sequence header mal reenviado
	// salen aquí como errores del decodificador.
	out, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-i", archivo, "-f", "null", "-").CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "" {
		t.Errorf("la grabación no decodifica limpia: %v\n%s", err, out)
	}
	// Una sola resolución en toda la grabación: el respaldo de 720p salió reducido.
	dims, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "frame=width,height", "-of", "csv=p=0", archivo).Output()
	if err != nil {
		t.Fatalf("ffprobe frames: %v", err)
	}
	vistos := map[string]bool{}
	for _, l := range strings.Split(strings.TrimSpace(string(dims)), "\n") {
		vistos[strings.Trim(l, ",")] = true
	}
	if len(vistos) != 1 || !vistos["640,360"] {
		t.Errorf("resoluciones en la grabación: %v; quería solo 640,360", vistos)
	}
	// Fotogramas clave cada 2 s, también a través del cambio de fuente.
	claves, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", "v:0",
		"-skip_frame", "nokey", "-show_entries", "frame=pts_time", "-of", "csv=p=0", archivo).Output()
	if err != nil {
		t.Fatalf("ffprobe claves: %v", err)
	}
	var prev float64 = -1
	for _, l := range strings.Split(strings.TrimSpace(string(claves)), "\n") {
		v, _ := strconv.ParseFloat(strings.Trim(l, ","), 64)
		if prev >= 0 && v-prev > 2.2 {
			t.Errorf("hay %.2f s entre dos fotogramas clave (en %.2f): quería 2 como máximo", v-prev, v)
		}
		prev = v
	}
}

// openMarker marca la fuente como abierta para que el resolvedor la dé por terminada la
// siguiente vez.
type openMarker struct {
	inner pull.Runner
	res   *hlsResolver
}

func (o openMarker) Open(ctx context.Context, spec pull.OpenSpec) (io.ReadCloser, func() error, error) {
	media := spec.Media
	o.res.mu.Lock()
	for src, u := range o.res.urls {
		if u == media {
			o.res.opened[src] = true
		}
	}
	o.res.mu.Unlock()
	return o.inner.Open(ctx, spec)
}

func genHLS(t *testing.T, ctx context.Context, dir, size string, freq, secs int) {
	t.Helper()
	cmd := exec.CommandContext(ctx, "sh", "-c", "mkdir -p "+dir+" && ffmpeg -v error "+
		"-f lavfi -i testsrc2=size="+size+":rate=30 -f lavfi -i sine=frequency="+strconv.Itoa(freq)+":sample_rate=48000 "+
		"-t "+strconv.Itoa(secs)+" -c:v libx264 -preset ultrafast -pix_fmt yuv420p -g 30 -c:a aac "+
		"-f hls -hls_time 2 -hls_playlist_type vod "+dir+"/index.m3u8")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generar HLS: %v\n%s", err, out)
	}
}

func ffprobeDuration(t *testing.T, ctx context.Context, path string) float64 {
	t.Helper()
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1", path).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	d, _ := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	return d
}

func firstLines(s string, n int) string {
	l := strings.Split(s, "\n")
	if len(l) > n {
		l = l[:n]
	}
	return strings.Join(l, "\n")
}

// TestURLSourceStallEndToEnd: la principal es un FLV por HTTP a ritmo real que, a los
// 5 s, deja de mandar datos SIN cerrar la conexión —lo que hace un directo que se
// congela—. El detector de congelamiento tiene que cambiar al respaldo.
func TestURLSourceStallEndToEnd(t *testing.T) {
	requireTool(t, "ffmpeg")
	requireTool(t, "ffprobe")
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	dir := t.TempDir()
	genHLS(t, ctx, filepath.Join(dir, "b"), "1280x720", 880, 6)
	mux := http.NewServeMux()
	mux.Handle("/b/", http.FileServer(http.Dir(dir)))
	mux.HandleFunc("/a/live.flv", func(w http.ResponseWriter, r *http.Request) {
		ff := exec.CommandContext(r.Context(), "ffmpeg", "-v", "error", "-re",
			"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=30",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
			"-t", "5", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "30",
			"-c:a", "aac", "-f", "flv", "pipe:1")
		ff.Stdout = flushWriter{w}
		_ = ff.Run()
		<-r.Context().Done() // congelado: la conexión sigue abierta, sin bytes
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { time.Sleep(300 * time.Millisecond); db.Close() }()
	cipher := testCipher(t)
	if err := db.Bootstrap(ctx, cipher); err != nil {
		t.Fatal(err)
	}
	on, seg := true, 0
	if _, err := db.UpdateRecordingSettings(ctx, store.RecordingSettingsPatch{Enabled: &on, SegmentMin: &seg}); err != nil {
		t.Fatal(err)
	}
	recDir := t.TempDir()
	factory := sinks.NewFactory(db, cipher, nil)
	factory.SetRecordingsDir(recDir)
	hub := relay.NewHub(nil)
	defer hub.Close()
	engine := relay.NewEngine(relay.EngineConfig{Hub: hub, Store: adapter{db}})
	engine.SetSinkProvider(func(req relay.SinkRequest) ([]*relay.Sink, error) {
		sessionID := req.SessionID
		rec, err := factory.BuildRecorder(ctx, sessionID)
		if err != nil || rec == nil {
			return nil, err
		}
		return []*relay.Sink{rec}, nil
	})

	res := &hlsResolver{
		urls:   map[string]string{"a": srv.URL + "/a/live.flv", "b": srv.URL + "/b/index.m3u8"},
		opened: map[string]bool{},
	}
	var mu sync.Mutex
	var eventos []string
	sup := pull.New(pull.Deps{Engine: engine, Resolver: res, Runner: openMarker{inner: pull.FFmpeg{}, res: res},
		Events: func(level, kind, msg string) { mu.Lock(); eventos = append(eventos, kind+": "+msg); mu.Unlock() }})
	inicio := time.Now()
	if err := sup.Start(ctx, pull.Config{
		Sources:      []pull.Source{{Name: "principal", URL: "a"}, {Name: "respaldo", URL: "b"}},
		StallTimeout: 3 * time.Second, EndGrace: time.Minute, PollInterval: 5 * time.Second,
	}); err != nil {
		t.Fatal(err)
	}
	fin := time.Now().Add(60 * time.Second)
	for sup.Running() && time.Now().Before(fin) {
		time.Sleep(100 * time.Millisecond)
	}
	mu.Lock()
	todo := strings.Join(eventos, "\n")
	mu.Unlock()
	t.Logf("eventos (%.1fs):\n%s", time.Since(inicio).Seconds(), todo)
	if sup.Running() {
		sup.Stop()
		t.Fatal("la sesión no terminó sola")
	}
	if !strings.Contains(todo, "principal: sin video durante 3s") || !strings.Contains(todo, "cambio a respaldo") {
		t.Errorf("no detectó el congelamiento o no cambió al respaldo")
	}
	for engine.SessionID() != 0 && time.Now().Before(fin) {
		time.Sleep(50 * time.Millisecond)
	}
	grabaciones, err := db.ListRecordings(ctx, 0, 10, 0)
	if err != nil || len(grabaciones) != 1 {
		t.Fatalf("grabaciones = %d (%v), quería 1", len(grabaciones), err)
	}
	archivo := filepath.Join(recDir, filepath.FromSlash(grabaciones[0].Path))
	if d := ffprobeDuration(t, ctx, archivo); d < 9.5 || d > 12.5 {
		t.Errorf("duración = %.2f s, quería ~11 (5 + 6)", d)
	}
	out, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-i", archivo, "-f", "null", "-").CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "" {
		t.Errorf("la grabación no decodifica limpia: %v\n%s", err, out)
	}
}

// flushWriter vacía cada escritura al cliente: sin esto, net/http retendría el FLV en su
// búfer y la fuente no parecería «en vivo».
type flushWriter struct{ w http.ResponseWriter }

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if fl, ok := f.w.(http.Flusher); ok {
		fl.Flush()
	}
	return n, err
}

// capturaRTMP lee con ffmpeg un stream de un sink de pruebas, reintentando hasta que
// aparezca, y lo guarda en archivo. La hora de llegada no se saca de aquí (ffmpeg tarda en
// sondear antes de escribir nada) sino de los contadores del hub.
type capturaRTMP struct {
	archivo string
	done    chan struct{}
}

func capturarRTMP(ctx context.Context, url, archivo string) *capturaRTMP {
	c := &capturaRTMP{archivo: archivo, done: make(chan struct{})}
	go func() {
		defer close(c.done)
		for ctx.Err() == nil {
			cmd := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-rw_timeout", "15000000",
				"-i", url, "-c", "copy", "-f", "flv", "-y", archivo)
			if cmd.Run() == nil {
				return // hubo stream y terminó: no se reintenta
			}
			if st, err := os.Stat(archivo); err == nil && st.Size() > 0 {
				return
			}
			select {
			case <-ctx.Done():
			case <-time.After(150 * time.Millisecond):
			}
		}
	}()
	return c
}

// primerEnvio apunta cuándo el hub vio por primera vez bytes enviados a cada destino.
func primerEnvio(ctx context.Context, hub *relay.Hub) (get func(id int64) time.Time) {
	var mu sync.Mutex
	vistos := map[int64]time.Time{}
	go func() {
		for ctx.Err() == nil {
			for id, m := range hub.Snapshot() {
				if m.BytesSent > 0 {
					mu.Lock()
					if _, ok := vistos[id]; !ok {
						vistos[id] = time.Now()
					}
					mu.Unlock()
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
	return func(id int64) time.Time {
		mu.Lock()
		defer mu.Unlock()
		return vistos[id]
	}
}

// lanzarDirectoSilencioYTono emite un HLS en vivo (a ritmo real, con -re) cuyo audio es
// silencio los primeros silencio segundos y luego un tono. Un HLS ya completo no sirve:
// ffmpeg lo leería de golpe y el audio «empezaría» al instante en tiempo de pared.
// Vuelve cuando ya hay un primer segmento.
func lanzarDirectoSilencioYTono(t *testing.T, ctx context.Context, dir string, silencio, total int) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-re",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=30",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000,volume=0:enable='lt(t,"+strconv.Itoa(silencio)+")'",
		"-t", strconv.Itoa(total), "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "30",
		"-c:a", "aac", "-f", "hls", "-hls_time", "2", "-hls_playlist_type", "event", filepath.Join(dir, "index.m3u8"))
	if err := cmd.Start(); err != nil {
		t.Fatalf("lanzar el directo: %v", err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	limite := time.Now().Add(15 * time.Second)
	for time.Now().Before(limite) {
		if b, err := os.ReadFile(filepath.Join(dir, "index.m3u8")); err == nil && strings.Contains(string(b), ".ts") {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("el directo de prueba no produjo segmentos")
}

// ffprobeLineas devuelve las líneas CSV que ffprobe da para las opciones dadas.
func ffprobeLineas(t *testing.T, ctx context.Context, args ...string) []string {
	t.Helper()
	out, err := exec.CommandContext(ctx, "ffprobe", append([]string{"-v", "error"}, args...)...).Output()
	if err != nil {
		t.Fatalf("ffprobe %v: %v", args, err)
	}
	var ls []string
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if l = strings.Trim(strings.TrimSpace(l), ","); l != "" {
			ls = append(ls, l)
		}
	}
	return ls
}

// TestURLSourceReelsEndToEnd: con un reel de espera y un directo HLS que tarda 6 s en
// tener audio, el destino «Desde el inicio» recibe video enseguida (el reel y luego el
// directo, con los timestamps siempre hacia delante y UNA sola resolución) y el destino
// «Al iniciar el audio» no recibe nada hasta que el audio suena y entonces arranca en un
// fotograma clave. Va contra los mediamtx de deploy/test-compose.yml.
func TestURLSourceReelsEndToEnd(t *testing.T) {
	requireTool(t, "ffmpeg")
	requireTool(t, "ffprobe")
	requireSink(t, "localhost:19351")
	requireSink(t, "localhost:19352")
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()

	// 1. Un reel vertical de 4 s con audio (el directo se lanza más abajo).
	dir := t.TempDir()
	reelsDir := filepath.Join(dir, "reels")
	if err := os.MkdirAll(reelsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "testsrc2=size=360x640:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=660:sample_rate=44100",
		"-t", "4", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "25",
		"-c:a", "aac", filepath.Join(reelsDir, "reel.mp4")).CombinedOutput(); err != nil {
		t.Fatalf("generar el reel: %v\n%s", err, out)
	}
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()

	// 2. Motor con dos destinos RTMP: «start» (desde el inicio) y «audio» (al audio).
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { time.Sleep(300 * time.Millisecond); db.Close() }()
	if err := db.Bootstrap(ctx, testCipher(t)); err != nil {
		t.Fatal(err)
	}
	sufijo := time.Now().UnixNano()
	claveStart, claveAudio := fmt.Sprintf("rs%d", sufijo), fmt.Sprintf("ra%d", sufijo)
	nuevoSink := func(id int64, nombre, base, clave string) *relay.Sink {
		return relay.NewSink(relay.SinkConfig{
			ID: id, Name: nombre,
			NewPub: func() (relay.Publisher, error) {
				return rtmpio.NewPublisher(rtmpio.PublisherConfig{URL: base, StreamKey: crypto.Secret(clave)})
			},
		})
	}
	hub := relay.NewHub(nil)
	defer hub.Close()
	engine := relay.NewEngine(relay.EngineConfig{Hub: hub, Store: adapter{db}})
	var fases []string
	var fmu sync.Mutex
	engine.SetSinkProvider(func(req relay.SinkRequest) ([]*relay.Sink, error) {
		fmu.Lock()
		fases = append(fases, fmt.Sprintf("%d", req.Phase))
		fmu.Unlock()
		var out []*relay.Sink
		if req.Phase == relay.PhaseAll || req.Phase == relay.PhaseBeforeAudio {
			out = append(out, nuevoSink(1, "start", sinkA, claveStart))
		}
		if req.Phase == relay.PhaseAll || req.Phase == relay.PhaseAtAudio {
			out = append(out, nuevoSink(2, "audio", sinkB, claveAudio))
		}
		return out, nil
	})

	// 3. Lectores de cada destino, que esperan a que aparezca el stream.
	envio := primerEnvio(ctx, hub)
	capStart := capturarRTMP(ctx, sinkA+"/"+claveStart, filepath.Join(t.TempDir(), "start.flv"))
	capAudio := capturarRTMP(ctx, sinkB+"/"+claveAudio, filepath.Join(t.TempDir(), "audio.flv"))

	// 4. Supervisor con ffmpeg de verdad, reels y formato fijo (480 de alto: rápido y distinto de los 640x360 del directo).
	res := &hlsResolver{urls: map[string]string{"a": srv.URL + "/live/index.m3u8"}, opened: map[string]bool{}}
	var mu sync.Mutex
	var eventos []string
	// El directo (6 s de silencio y luego tono) y el reloj de las comprobaciones arrancan juntos.
	inicio := time.Now()
	lanzarDirectoSilencioYTono(t, ctx, filepath.Join(dir, "live"), 6, 18)
	sup := pull.New(pull.Deps{
		Engine:   engine,
		Resolver: res,
		Runner:   openMarker{inner: pull.FFmpeg{Encoder: "libx264"}, res: res},
		HasAudio: func(p string) bool { return pull.FFmpeg{}.HasAudio(ctx, p) },
		Events: func(level, kind, msg string) {
			mu.Lock()
			eventos = append(eventos, fmt.Sprintf("+%.1fs %s: %s", time.Since(inicio).Seconds(), kind, msg))
			mu.Unlock()
		},
	})
	err = sup.Start(ctx, pull.Config{
		Sources:      []pull.Source{{Name: "principal", URL: "a"}},
		StallTimeout: 8 * time.Second, EndGrace: 3 * time.Second, PollInterval: 5 * time.Second,
		Reels:  &pull.ReelsConfig{Dir: reelsDir},
		Audio:  &pull.AudioWait{ThresholdDB: -50, Min: time.Second, MaxWait: 40 * time.Second},
		Encode: &pull.Encode{Kbps: 800, KeyframeSeconds: 2, MaxHeight: 480, Fixed: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	fin := time.Now().Add(90 * time.Second)
	for sup.Running() && time.Now().Before(fin) {
		time.Sleep(100 * time.Millisecond)
	}
	if sup.Running() {
		sup.Stop()
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("la sesión no terminó sola; eventos: %v", eventos)
	}
	time.Sleep(2 * time.Second) // que los lectores vacíen lo último
	cancel()
	<-capStart.done
	<-capAudio.done
	mu.Lock()
	t.Logf("eventos:\n  %s", strings.Join(eventos, "\n  "))
	mu.Unlock()
	fmu.Lock()
	t.Logf("fases pedidas al provider: %v", fases)
	fmu.Unlock()

	// 5. Cuándo empezó cada destino.
	tStart, tAudio := envio(1), envio(2)
	if tStart.IsZero() {
		t.Fatal("el destino «desde el inicio» nunca recibió video")
	}
	if tAudio.IsZero() {
		t.Fatal("el destino «al iniciar el audio» nunca recibió video")
	}
	t.Logf("start a +%.1fs, audio a +%.1fs", tStart.Sub(inicio).Seconds(), tAudio.Sub(inicio).Seconds())
	if d := tAudio.Sub(inicio); d < 6*time.Second {
		t.Errorf("el destino audio recibió a los %v, antes de que el directo tuviera audio (6 s de silencio)", d)
	}
	if tAudio.Sub(tStart) < 2*time.Second {
		t.Errorf("el destino audio empezó solo %v después del start", tAudio.Sub(tStart))
	}

	// 6. El destino start: timestamps hacia delante y una sola resolución, que es la del
	// formato fijo (aquí 480 de alto, no 1920x1080, para que el test sea rápido).
	ctxP := context.Background()
	prev := -1.0
	for _, l := range ffprobeLineas(t, ctxP, "-select_streams", "v:0", "-show_entries", "packet=dts_time",
		"-of", "csv=p=0", capStart.archivo) {
		v, err := strconv.ParseFloat(l, 64)
		if err != nil {
			t.Fatalf("dts_time ilegible %q: %v", l, err)
		}
		if v < prev {
			t.Fatalf("timestamp que retrocede en el destino start: %.3f tras %.3f", v, prev)
		}
		prev = v
	}
	w, h := pull.FixedSize(480)
	vistos := map[string]bool{}
	for _, l := range ffprobeLineas(t, ctxP, "-select_streams", "v:0", "-show_entries",
		"frame=width,height", "-of", "csv=p=0", capStart.archivo) {
		vistos[l] = true
	}
	if quiero := fmt.Sprintf("%d,%d", w, h); len(vistos) != 1 || !vistos[quiero] {
		t.Errorf("resoluciones en el destino start: %v; quería solo %s", vistos, quiero)
	}
	if dur := ffprobeDuration(t, ctxP, capStart.archivo); dur < 10 {
		t.Errorf("el destino start duró %.1f s: tenía que cubrir el reel y el directo", dur)
	}

	// 7. El destino audio arranca en un fotograma clave y decodifica limpio.
	// El lector se engancha pronto (reintenta cada 150 ms), así que el primer paquete que
	// guarda es el primero que mediamtx le sirve, no uno elegido por alineación: si el
	// publisher no abriera en keyframe, aquí se vería.
	banderas := ffprobeLineas(t, ctxP, "-select_streams", "v:0", "-show_entries", "packet=flags",
		"-of", "csv=p=0", capAudio.archivo)
	if len(banderas) == 0 || !strings.HasPrefix(banderas[0], "K") {
		t.Errorf("el destino audio no empezó con un fotograma clave: %v", firstLines(strings.Join(banderas, "\n"), 3))
	}
}
