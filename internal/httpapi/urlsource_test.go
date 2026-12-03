package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/aprendomx/splitstream/internal/pull"
)

type fakeURLSource struct {
	mu      sync.Mutex
	started []pull.Config
	stops   int
	err     error
	status  pull.Status
}

func (f *fakeURLSource) Start(_ context.Context, cfg pull.Config) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.started = append(f.started, cfg)
	return nil
}

func (f *fakeURLSource) Stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops++
}

func (f *fakeURLSource) Status() pull.Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}

func decodeURLSource(t *testing.T, body []byte) urlSourceDTO {
	t.Helper()
	var out urlSourceDTO
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decodificar: %v — %s", err, body)
	}
	return out
}

const fuentesMananera = `{"stall_seconds":15,"end_grace_seconds":240,"wait_minutes":20,"poll_seconds":20,
	"return_to_primary":true,"max_height":720,"sources":[
	{"name":"Gobierno de México","url":"https://www.youtube.com/@GobiernodeMexico/live"},
	{"name":"CEPROPIE","url":"https://www.youtube.com/@cepropie/live"}]}`

func TestURLSourceGuardarYLeer(t *testing.T) {
	srv, _, _, _, cookies := newDestServer(t)
	srv.urlSource = &fakeURLSource{status: pull.Status{State: pull.StateIdle, Current: -1}}
	srv.urlTools = func() (bool, bool) { return true, false }

	rec := do(t, srv, cookies, http.MethodGet, "/api/url-source", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET: %d — %s", rec.Code, rec.Body.String())
	}
	got := decodeURLSource(t, rec.Body.Bytes())
	if got.Settings.StallSeconds != 12 || len(got.Settings.Sources) != 0 || got.Run.State != "idle" ||
		!got.Tools.FFmpeg || got.Tools.YtDlp {
		t.Errorf("GET inicial = %+v", got)
	}
	if got.Settings.Sources == nil || got.Run.Sources == nil {
		t.Error("las listas vacías deben salir como [] y no como null: el panel las recorre")
	}

	rec = do(t, srv, cookies, http.MethodPut, "/api/url-source", fuentesMananera)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT: %d — %s", rec.Code, rec.Body.String())
	}
	got = decodeURLSource(t, rec.Body.Bytes())
	if len(got.Settings.Sources) != 2 || got.Settings.Sources[1].Name != "CEPROPIE" || got.Settings.MaxHeight != 720 {
		t.Errorf("PUT = %+v", got.Settings)
	}
}

func TestURLSourceRechazaURLsQueFFmpegNoDebeAbrir(t *testing.T) {
	srv, _, _, _, cookies := newDestServer(t)
	for _, mala := range []string{"file:///etc/passwd", "concat:a|b", "youtube.com/sin-esquema"} {
		body := `{"stall_seconds":12,"end_grace_seconds":180,"wait_minutes":0,"poll_seconds":30,"max_height":1080,
			"sources":[{"name":"x","url":"` + mala + `"}]}`
		rec := do(t, srv, cookies, http.MethodPut, "/api/url-source", body)
		if rec.Code != http.StatusBadRequest || errorCodeDe(t, rec) != codeInvalidInput {
			t.Errorf("%q: %d — %s", mala, rec.Code, rec.Body.String())
		}
	}
	rec := do(t, srv, cookies, http.MethodPut, "/api/url-source",
		`{"stall_seconds":1,"end_grace_seconds":180,"wait_minutes":0,"poll_seconds":30,"max_height":1080,"sources":[]}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("stall_seconds=1: %d — %s", rec.Code, rec.Body.String())
	}
}

func TestURLSourceArrancarConLoGuardado(t *testing.T) {
	srv, _, _, _, cookies := newDestServer(t)
	fu := &fakeURLSource{}
	srv.urlSource = fu
	srv.urlTools = func() (bool, bool) { return true, true }

	rec := do(t, srv, cookies, http.MethodPost, "/api/url-source/start", "")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("sin fuentes: %d — %s", rec.Code, rec.Body.String())
	}

	do(t, srv, cookies, http.MethodPut, "/api/url-source", fuentesMananera)
	rec = do(t, srv, cookies, http.MethodPost, "/api/url-source/start", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("start: %d — %s", rec.Code, rec.Body.String())
	}
	if len(fu.started) != 1 {
		t.Fatalf("Start llamado %d veces", len(fu.started))
	}
	c := fu.started[0]
	if len(c.Sources) != 2 || c.Sources[0].Name != "Gobierno de México" || c.WaitLive.Minutes() != 20 ||
		c.StallTimeout.Seconds() != 15 || c.EndGrace.Seconds() != 240 || !c.ReturnToPrimary || c.MaxHeight != 720 {
		t.Errorf("config = %+v", c)
	}

	// La espera se puede cambiar para un arranque concreto sin tocar lo guardado.
	rec = do(t, srv, cookies, http.MethodPost, "/api/url-source/start", `{"wait_minutes":0}`)
	if rec.Code != http.StatusOK || fu.started[1].WaitLive != 0 {
		t.Errorf("wait_minutes=0: %d — %+v", rec.Code, fu.started)
	}
	rec = do(t, srv, cookies, http.MethodPost, "/api/url-source/start", `{"wait_minutes":-3}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("wait_minutes=-3: %d", rec.Code)
	}

	fu.err = pull.ErrRunning
	rec = do(t, srv, cookies, http.MethodPost, "/api/url-source/start", "")
	if rec.Code != http.StatusConflict {
		t.Errorf("ya en marcha: %d — %s", rec.Code, rec.Body.String())
	}

	rec = do(t, srv, cookies, http.MethodPost, "/api/url-source/stop", "")
	if rec.Code != http.StatusOK || fu.stops != 1 {
		t.Errorf("stop: %d, stops=%d", rec.Code, fu.stops)
	}
}

func TestURLSourceExigeLasHerramientas(t *testing.T) {
	srv, _, _, _, cookies := newDestServer(t)
	fu := &fakeURLSource{}
	srv.urlSource = fu
	do(t, srv, cookies, http.MethodPut, "/api/url-source", fuentesMananera)

	srv.urlTools = func() (bool, bool) { return false, true }
	if rec := do(t, srv, cookies, http.MethodPost, "/api/url-source/start", ""); rec.Code != http.StatusConflict {
		t.Errorf("sin ffmpeg: %d — %s", rec.Code, rec.Body.String())
	}
	srv.urlTools = func() (bool, bool) { return true, false }
	if rec := do(t, srv, cookies, http.MethodPost, "/api/url-source/start", ""); rec.Code != http.StatusConflict {
		t.Errorf("sin yt-dlp con fuentes de YouTube: %d — %s", rec.Code, rec.Body.String())
	}
	// Un HLS directo no necesita yt-dlp.
	do(t, srv, cookies, http.MethodPut, "/api/url-source",
		`{"stall_seconds":12,"end_grace_seconds":180,"wait_minutes":0,"poll_seconds":30,"max_height":1080,
		"sources":[{"name":"hls","url":"https://cdn.example.com/live/index.m3u8"}]}`)
	if rec := do(t, srv, cookies, http.MethodPost, "/api/url-source/start", ""); rec.Code != http.StatusOK {
		t.Errorf("HLS directo sin yt-dlp: %d — %s", rec.Code, rec.Body.String())
	}
	if len(fu.started) != 1 {
		t.Errorf("Start llamado %d veces, quería 1", len(fu.started))
	}
}

func TestURLSourceConEmisionEnCurso(t *testing.T) {
	srv, _, eng, _, cookies := newDestServer(t)
	fu := &fakeURLSource{}
	srv.urlSource = fu
	srv.urlTools = func() (bool, bool) { return true, true }
	do(t, srv, cookies, http.MethodPut, "/api/url-source", fuentesMananera)
	eng.setLive(3) // OBS ya está publicando
	rec := do(t, srv, cookies, http.MethodPost, "/api/url-source/start", "")
	if rec.Code != http.StatusConflict || len(fu.started) != 0 {
		t.Errorf("con emisión en curso: %d — %s", rec.Code, rec.Body.String())
	}
}

func TestURLSourceSinControlador(t *testing.T) {
	srv, _, _, _, cookies := newDestServer(t)
	srv.urlTools = func() (bool, bool) { return true, true }
	do(t, srv, cookies, http.MethodPut, "/api/url-source", fuentesMananera)
	if rec := do(t, srv, cookies, http.MethodPost, "/api/url-source/start", ""); rec.Code != http.StatusConflict {
		t.Errorf("sin controlador: %d", rec.Code)
	}
	if rec := do(t, srv, cookies, http.MethodPost, "/api/url-source/stop", ""); rec.Code != http.StatusOK {
		t.Errorf("stop sin controlador: %d", rec.Code)
	}
}

func TestURLSourceRecodificar(t *testing.T) {
	srv, _, _, _, cookies := newDestServer(t)
	fu := &fakeURLSource{}
	srv.urlSource = fu
	srv.urlTools = func() (bool, bool) { return true, true }
	srv.urlEncoder = "h264_videotoolbox"

	// Sin pedirlo, se copia.
	do(t, srv, cookies, http.MethodPut, "/api/url-source", fuentesMananera)
	do(t, srv, cookies, http.MethodPost, "/api/url-source/start", "")
	if fu.started[0].Encode != nil {
		t.Fatalf("sin transcode no debe recodificar: %+v", fu.started[0].Encode)
	}

	body := `{"stall_seconds":15,"end_grace_seconds":240,"wait_minutes":20,"poll_seconds":20,
		"return_to_primary":true,"max_height":1080,"transcode":true,"video_kbps":0,"keyframe_seconds":2,
		"sources":[{"name":"Gobierno","url":"https://www.youtube.com/@GobiernodeMexico/live"}]}`
	rec := do(t, srv, cookies, http.MethodPut, "/api/url-source", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT: %d — %s", rec.Code, rec.Body.String())
	}
	got := decodeURLSource(t, rec.Body.Bytes())
	if !got.Settings.Transcode || got.Tools.Encoder != "h264_videotoolbox" || got.Tools.AutoVideoKbps != 6800 {
		t.Errorf("PUT = %+v / %+v", got.Settings, got.Tools)
	}
	do(t, srv, cookies, http.MethodPost, "/api/url-source/start", "")
	e := fu.started[1].Encode
	if e == nil || e.Kbps != 6800 || e.KeyframeSeconds != 2 || e.MaxHeight != 1080 {
		t.Errorf("Encode = %+v, quería 6800 kbps automáticos, 2 s, 1080", e)
	}

	// Un bitrate a mano manda sobre el automático.
	rec = do(t, srv, cookies, http.MethodPut, "/api/url-source",
		strings.Replace(body, `"video_kbps":0`, `"video_kbps":4000`, 1))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT 4000: %d — %s", rec.Code, rec.Body.String())
	}
	do(t, srv, cookies, http.MethodPost, "/api/url-source/start", "")
	if e := fu.started[2].Encode; e == nil || e.Kbps != 4000 {
		t.Errorf("Encode = %+v, quería 4000 kbps", e)
	}
}
