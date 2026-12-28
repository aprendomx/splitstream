package pull

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const cookiesPrueba = ".youtube.com\tTRUE\t/\tTRUE\t0\tSID\tx\n"

// yt-dlp falso que anota en registro "con" o "sin" según reciba --cookies. Con cookies
// contesta conBloqueo; sin ellas, el bloqueo solo si sinBloqueo.
func ytDlpCookies(t *testing.T, registro string, sinBloqueo bool) string {
	t.Helper()
	sin := `printf 'abc\tis_live\tT\nhttps://v.test/m.m3u8\n'`
	if sinBloqueo {
		sin = `echo '` + avisoBot + `' >&2; exit 1`
	}
	return ytDlpFalso(t, `for a in "$@"; do
  if [ "$a" = "--cookies" ]; then echo con >> "`+registro+`"; echo '`+avisoBot+`' >&2; exit 1; fi
done
echo sin >> "`+registro+`"
`+sin+"\n")
}

func leerRegistro(t *testing.T, ruta string) string {
	t.Helper()
	b, err := os.ReadFile(ruta) //nolint:gosec // G304: archivo del test
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return strings.Join(strings.Fields(string(b)), " ")
}

// Cookies caducadas: YouTube bloquea con ellas y responde sin ellas. Se sigue sin cookies
// y no se vuelven a mandar mientras no cambien.
func TestResolveSinCookiesSiYouTubeLasRechaza(t *testing.T) {
	registro := filepath.Join(t.TempDir(), "registro")
	datos := []byte(cookiesPrueba)
	y := &YtDlp{
		Path:    ytDlpCookies(t, registro, false),
		Cookies: func(context.Context) ([]byte, error) { return datos, nil },
	}
	ctx := context.Background()
	res, err := y.Resolve(ctx, "https://youtu.be/abc", "", 0)
	if err != nil || res.Status != StatusLive || !res.CookiesRechazadas {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if !y.CookiesRechazadas(ctx) {
		t.Error("las cookies deben quedar marcadas como rechazadas")
	}
	res, err = y.Resolve(ctx, "https://youtu.be/abc", "", 0)
	if err != nil || res.Status != StatusLive || !res.CookiesRechazadas {
		t.Fatalf("segunda: res = %+v, err = %v", res, err)
	}
	if got := leerRegistro(t, registro); got != "con sin sin" {
		t.Errorf("consultas = %q, quería «con sin sin»", got)
	}

	// Cookies nuevas: se vuelven a probar.
	datos = []byte(cookiesPrueba + ".youtube.com\tTRUE\t/\tTRUE\t0\tHSID\ty\n")
	if y.CookiesRechazadas(ctx) {
		t.Error("las cookies nuevas no están rechazadas")
	}
	if _, err := y.Resolve(ctx, "https://youtu.be/abc", "", 0); err != nil {
		t.Fatal(err)
	}
	if got := leerRegistro(t, registro); got != "con sin sin con sin" {
		t.Errorf("consultas = %q", got)
	}
}

// Si sin cookies también bloquea, es la IP: sigue el bloqueo y las cookies no se marcan.
func TestResolveConBloqueoDeIPNoCulpaALasCookies(t *testing.T) {
	registro := filepath.Join(t.TempDir(), "registro")
	y := &YtDlp{
		Path:    ytDlpCookies(t, registro, true),
		Cookies: func(context.Context) ([]byte, error) { return []byte(cookiesPrueba), nil },
	}
	ctx := context.Background()
	res, err := y.Resolve(ctx, "https://youtu.be/abc", "", 0)
	if !errors.Is(err, ErrBlocked) || res.CookiesRechazadas {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if y.CookiesRechazadas(ctx) {
		t.Error("no hay que culpar a las cookies")
	}
	if got := leerRegistro(t, registro); got != "con sin" {
		t.Errorf("consultas = %q", got)
	}
}

// resolverRechazo contesta como si YouTube hubiera rechazado las cookies.
type resolverRechazo struct{}

func (resolverRechazo) Resolve(context.Context, string, string, int) (Resolved, error) {
	return Resolved{Status: StatusOffline, CookiesRechazadas: true}, nil
}

func TestAvisoDeCookiesRechazadasUnaVezPorSesion(t *testing.T) {
	var kinds []string
	s := New(Deps{Resolver: resolverRechazo{}, now: func() time.Time { return time.Unix(1000, 0) },
		Events: func(_, kind, _ string) { kinds = append(kinds, kind) }})
	s.cfg = Config{Sources: []Source{{URL: "https://youtu.be/a"}, {URL: "https://youtu.be/b"}}}.normalize()
	s.sources = make([]SourceState, 2)
	s.cooling = make([]time.Time, 2)
	s.resolved = make([]Resolved, 2)
	s.state = StateWaiting
	for range 3 {
		s.probeRange(context.Background(), 0, 1)
		s.probeRange(context.Background(), 1, 2)
	}
	if got := strings.Join(kinds, " "); got != "youtube_cookies_rejected" {
		t.Errorf("eventos = %q", got)
	}
	// Al subir cookies nuevas se vuelve a avisar si también fallan.
	s.ReintentarYouTube()
	s.probeRange(context.Background(), 0, 1)
	if len(kinds) != 2 {
		t.Errorf("eventos = %v", kinds)
	}
}
