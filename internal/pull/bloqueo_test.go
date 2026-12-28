package pull

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const avisoBot = "ERROR: [youtube] abc: Sign in to confirm you’re not a bot. Use --cookies-from-browser or --cookies"

func TestEsBloqueo(t *testing.T) {
	for msg, want := range map[string]bool{
		avisoBot: true,
		"ERROR: unable to download webpage: HTTP Error 429: Too Many Requests": true,
		"ERROR: [youtube] abc: Sign in to confirm your age":                    false,
		"ERROR: [youtube] abc: Video unavailable":                              false,
	} {
		if got := esBloqueo(msg); got != want {
			t.Errorf("esBloqueo(%q) = %v", msg, got)
		}
	}
}

func TestBloqueoDuplicaLaEsperaHastaElTope(t *testing.T) {
	var b bloqueo
	t0 := time.Unix(1000, 0)
	if !b.anotar(t0, t0.Add(time.Second)) {
		t.Fatal("el primero es nuevo")
	}
	// Una consulta que ya estaba en vuelo no alarga la espera.
	if b.anotar(t0, t0.Add(2*time.Second)) || b.espera != bloqueoInicial {
		t.Fatalf("espera = %s", b.espera)
	}
	// Ni lo levanta si salió bien.
	if b.levantar(t0) {
		t.Fatal("una consulta anterior al bloqueo no lo levanta")
	}
	now := t0
	for _, want := range []time.Duration{2 * bloqueoInicial, 4 * bloqueoInicial, bloqueoMax, bloqueoMax} {
		now = now.Add(time.Hour)
		if b.anotar(now, now) || b.espera != want {
			t.Fatalf("espera = %s, quería %s", b.espera, want)
		}
	}
	if got := b.hasta(time.Minute); !got.Equal(now.Add(time.Minute)) {
		t.Errorf("con tope: %s", got)
	}
	if !b.levantar(now.Add(time.Second)) || b.activo() {
		t.Error("una consulta buena posterior lo levanta")
	}
}

// resolverBloqueado contesta con un bloqueo a las URLs de YouTube mientras on.
type resolverBloqueado struct {
	mu    sync.Mutex
	on    bool
	calls map[string]int
}

func (r *resolverBloqueado) Resolve(_ context.Context, url, _ string, _ int) (Resolved, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls[url]++
	if r.on && esYouTube(url) {
		return Resolved{Status: StatusError}, ErrBlocked
	}
	return Resolved{Status: StatusOffline}, nil
}

func TestBloqueoEspaciaSoloYouTube(t *testing.T) {
	const yt1, yt2, hls = "https://www.youtube.com/@a/live", "https://youtu.be/b", "https://x.test/v.m3u8"
	now := time.Unix(1000, 0)
	res := &resolverBloqueado{on: true, calls: map[string]int{}}
	var kinds []string
	s := New(Deps{Resolver: res, now: func() time.Time { return now },
		Events: func(_, kind, _ string) { kinds = append(kinds, kind) }})
	s.cfg = Config{Sources: []Source{{URL: yt1}, {URL: yt2}, {URL: hls}}, EndGrace: 3 * time.Minute}.normalize()
	s.sources = make([]SourceState, 3)
	s.cooling = make([]time.Time, 3)
	s.resolved = make([]Resolved, 3)
	s.state = StateWaiting
	// De una en una: el reparto en paralelo lo cubre bloqueo.anotar.
	sondear := func() {
		for i := range s.cfg.Sources {
			s.probeRange(context.Background(), i, i+1)
		}
	}
	espera := func(a, b, c int) {
		t.Helper()
		if res.calls[yt1] != a || res.calls[yt2] != b || res.calls[hls] != c {
			t.Fatalf("consultas = %v, quería %d %d %d", res.calls, a, b, c)
		}
	}

	sondear() // yt1 descubre el bloqueo; yt2 ya no pregunta
	espera(1, 0, 1)
	st := s.Status()
	if st.BlockedUntil == nil || !st.BlockedUntil.Equal(now.Add(bloqueoInicial)) {
		t.Fatalf("BlockedUntil = %v", st.BlockedUntil)
	}
	if st.Sources[1].Status != StatusError || st.Sources[1].LastError == "" {
		t.Errorf("la fuente saltada debe decir por qué: %+v", st.Sources[1])
	}
	now = now.Add(bloqueoInicial - time.Second)
	sondear()
	espera(1, 0, 2)

	// Sin nada al aire se pregunta antes de que EndGrace cierre la sesión.
	s.state = StateSwitching
	sondear()
	espera(2, 0, 3)
	now = now.Add(time.Minute) // EndGrace/3
	res.on = false
	sondear()
	espera(3, 1, 4)
	if s.Status().BlockedUntil != nil {
		t.Error("el bloqueo debía levantarse")
	}
	if got := strings.Join(kinds, " "); got != "url_source_blocked url_source_unblocked" {
		t.Errorf("eventos = %s", got)
	}
}

// ytDlpFalso escribe un ejecutable que hace de yt-dlp.
func ytDlpFalso(t *testing.T, cuerpo string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("usa un script de sh")
	}
	p := filepath.Join(t.TempDir(), "yt-dlp")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+cuerpo), 0o700); err != nil { //nolint:gosec // tiene que ser ejecutable
		t.Fatal(err)
	}
	return p
}

func TestResolveReconoceElBloqueo(t *testing.T) {
	y := YtDlp{Path: ytDlpFalso(t, "echo '"+avisoBot+"' >&2\nexit 1\n")}
	if _, err := y.Resolve(context.Background(), "https://youtu.be/abc", "", 0); !errors.Is(err, ErrBlocked) {
		t.Errorf("err = %v", err)
	}
	// En otro sitio no es el bloqueo de YouTube.
	if _, err := y.Resolve(context.Background(), "https://otro.test/v", "", 0); err == nil || errors.Is(err, ErrBlocked) {
		t.Errorf("otro sitio: err = %v", err)
	}
}

func TestResolveUsaUnaCopiaDeLasCookies(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	cookies := filepath.Join(t.TempDir(), "cookies.txt")
	if err := os.WriteFile(cookies, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	visto := filepath.Join(t.TempDir(), "visto")
	// Como yt-dlp: lee el archivo que recibe y lo reescribe al terminar.
	y := YtDlp{Cookies: CookiesDeArchivo(cookies), Path: ytDlpFalso(t, `while [ $# -gt 0 ]; do
  if [ "$1" = "--cookies" ]; then cat "$2" > "`+visto+`"; echo cambiado > "$2"; fi
  shift
done
printf 'abc\tis_upcoming\tT\n'
`)}
	if _, err := y.Resolve(context.Background(), "https://youtu.be/abc", "", 0); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(visto); string(b) != "original" {
		t.Errorf("yt-dlp recibió %q", b)
	}
	if b, _ := os.ReadFile(cookies); string(b) != "original" {
		t.Errorf("se modificó el original: %q", b)
	}
	if quedan, _ := os.ReadDir(dir); len(quedan) != 0 {
		t.Errorf("quedó la copia temporal: %v", quedan)
	}

	y.Cookies = CookiesDeArchivo(filepath.Join(dir, "no-existe"))
	if _, err := y.Resolve(context.Background(), "https://youtu.be/abc", "", 0); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("sin archivo: err = %v", err)
	}
}

func TestReintentarYouTubeQuitaLaEspera(t *testing.T) {
	s := &Supervisor{}
	s.bloqueo = bloqueo{desde: time.Now(), espera: bloqueoMax}
	s.ReintentarYouTube()
	if s.bloqueo.activo() {
		t.Error("sigue bloqueado")
	}
}
