package pull

import (
	"context"
	"errors"
	"testing"
)

func TestValidarCookies(t *testing.T) {
	const bueno = "# Netscape HTTP Cookie File\n" +
		"# comentario\n\n" +
		".youtube.com\tTRUE\t/\tTRUE\t1893456000\tSID\tabc\r\n" +
		"#HttpOnly_.youtube.com\tTRUE\t/\tTRUE\t1893456000\t__Secure-3PSID\tdef\n" +
		".google.com\tTRUE\t/\tTRUE\t1893456000\tNID\tghi\n"
	info, err := ValidarCookies([]byte("\xef\xbb\xbf" + bueno))
	if err != nil {
		t.Fatal(err)
	}
	if info.Total != 3 || info.YouTube != 2 {
		t.Errorf("info = %+v, quería 3 y 2", info)
	}

	casos := []struct {
		nombre string
		datos  string
		quiere error
	}{
		{"vacío", "  \n\n", ErrCookiesVacio},
		{"solo comentarios", "# Netscape HTTP Cookie File\n# nada\n", ErrCookiesFormato},
		{"JSON", `[{"domain":".youtube.com","name":"SID"}]`, ErrCookiesFormato},
		{"seis campos", ".youtube.com\tTRUE\t/\tTRUE\t0\tSID\n", ErrCookiesFormato},
		{"binario", "\x00\x01\x02", ErrCookiesFormato},
		{"sin YouTube", ".google.com\tTRUE\t/\tTRUE\t0\tNID\tx\n", ErrCookiesSinYouTube},
		// Un dominio que solo termina parecido no es YouTube.
		{"dominio parecido", ".notyoutube.com\tTRUE\t/\tTRUE\t0\tSID\tx\n", ErrCookiesSinYouTube},
	}
	for _, c := range casos {
		if _, err := ValidarCookies([]byte(c.datos)); !errors.Is(err, c.quiere) {
			t.Errorf("%s: err = %v, quería %v", c.nombre, err, c.quiere)
		}
	}
}

// Sin datos no se pasa --cookies: es lo que pasa cuando se borran desde el panel.
func TestResolveSinCookiesNoPasaLaOpcion(t *testing.T) {
	y := YtDlp{
		Cookies: func(context.Context) ([]byte, error) { return nil, nil },
		Path: ytDlpFalso(t, `for a in "$@"; do [ "$a" = "--cookies" ] && { echo "pasó --cookies" >&2; exit 1; }; done
printf 'abc\tis_upcoming\tT\n'
`),
	}
	if _, err := y.Resolve(context.Background(), "https://youtu.be/abc", "", 0); err != nil {
		t.Fatal(err)
	}
}
