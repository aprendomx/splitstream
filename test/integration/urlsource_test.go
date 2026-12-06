//go:build integration

package integration

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aprendomx/splitstream/internal/pull"
	"github.com/aprendomx/splitstream/internal/relay"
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
