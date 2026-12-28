package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const cookiesValidas = "# Netscape HTTP Cookie File\n" +
	".youtube.com\tTRUE\t/\tTRUE\t1893456000\tSID\tvalor-muy-secreto\n" +
	".google.com\tTRUE\t/\tTRUE\t1893456000\tNID\tx\n"

func estadoCookies(t *testing.T, rec *httptest.ResponseRecorder) ytdlpCookiesDTO {
	t.Helper()
	var dto ytdlpCookiesDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
		t.Fatalf("respuesta: %v (%s)", err, rec.Body)
	}
	return dto
}

func TestCookiesDesdeElPanel(t *testing.T) {
	avisos := 0
	srv, db := newTestServer(t, func(c *Config) { c.CookiesChanged = func() { avisos++ } })
	cookies := login(t, srv)

	if dto := estadoCookies(t, do(t, srv, cookies, http.MethodGet, "/api/url-source/cookies", "")); dto.Source != "none" {
		t.Errorf("al empezar source = %q", dto.Source)
	}

	rec := subirLogo(t, srv, cookies, "/api/url-source/cookies", "cookies.txt", []byte(cookiesValidas))
	if rec.Code != http.StatusOK {
		t.Fatalf("subir: %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "valor-muy-secreto") {
		t.Error("la respuesta enseña las cookies")
	}
	dto := estadoCookies(t, rec)
	if dto.Source != "panel" || dto.Cookies != 2 || dto.YouTubeCookies != 1 || dto.UploadedAt == nil {
		t.Errorf("tras subir = %+v", dto)
	}
	if avisos != 1 {
		t.Errorf("avisos = %d, quería 1", avisos)
	}
	// Lo que guarda la base se descifra a lo mismo que se subió.
	if got, _ := db.YtDlpCookies(context.Background(), srv.cipher); string(got) != cookiesValidas {
		t.Errorf("guardado = %q", got)
	}
	// La tarjeta de la fuente por URL lo sabe, para el aviso de cookies caducadas.
	var fuente urlSourceDTO
	json.Unmarshal(do(t, srv, cookies, http.MethodGet, "/api/url-source", "").Body.Bytes(), &fuente)
	if !fuente.Tools.YouTubeCookies {
		t.Error("tools.youtube_cookies = false con cookies subidas")
	}
	// Queda en el registro.
	evs, _ := db.RecentEvents(context.Background(), 10)
	if len(evs) == 0 || evs[0].Kind != "youtube_cookies_uploaded" {
		t.Errorf("eventos = %+v", evs)
	}

	rec = do(t, srv, cookies, http.MethodDelete, "/api/url-source/cookies", "")
	if rec.Code != http.StatusOK || estadoCookies(t, rec).Source != "none" {
		t.Fatalf("borrar: %d %s", rec.Code, rec.Body)
	}
	if got, _ := db.YtDlpCookies(context.Background(), srv.cipher); got != nil {
		t.Error("siguen en la base tras borrar")
	}
	if avisos != 2 {
		t.Errorf("avisos = %d, quería 2", avisos)
	}
}

func TestCookiesRechazaArchivosQueNoSirven(t *testing.T) {
	srv, db := newTestServer(t)
	cookies := login(t, srv)
	casos := map[string][]byte{
		"vacío":       []byte("\n"),
		"JSON":        []byte(`[{"domain":".youtube.com"}]`),
		"sin YouTube": []byte(".google.com\tTRUE\t/\tTRUE\t0\tNID\tx\n"),
		"enorme":      bytes.Repeat([]byte("a"), 1<<20+10),
	}
	for nombre, datos := range casos {
		rec := subirLogo(t, srv, cookies, "/api/url-source/cookies", "c.txt", datos)
		if rec.Code != http.StatusBadRequest && rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("%s: código %d %s", nombre, rec.Code, rec.Body)
		}
	}
	if info, _ := db.YtDlpCookiesInfo(context.Background()); info != nil {
		t.Errorf("guardó algo: %+v", info)
	}
}

func TestCookiesConLaVariableMandaLaVariable(t *testing.T) {
	srv, _ := newTestServer(t, func(c *Config) { c.YtDlpCookiesEnv = "/etc/splitstream/cookies.txt" })
	cookies := login(t, srv)
	dto := estadoCookies(t, do(t, srv, cookies, http.MethodGet, "/api/url-source/cookies", ""))
	if dto.Source != "env" || dto.EnvPath != "/etc/splitstream/cookies.txt" {
		t.Errorf("estado = %+v", dto)
	}
	if rec := subirLogo(t, srv, cookies, "/api/url-source/cookies", "c.txt", []byte(cookiesValidas)); rec.Code != http.StatusConflict {
		t.Errorf("subir con variable: %d", rec.Code)
	}
	if rec := do(t, srv, cookies, http.MethodDelete, "/api/url-source/cookies", ""); rec.Code != http.StatusConflict {
		t.Errorf("borrar con variable: %d", rec.Code)
	}
}

func TestCookiesPidenSesion(t *testing.T) {
	srv, _ := newTestServer(t)
	for _, m := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		rec := do(t, srv, nil, m, "/api/url-source/cookies", "")
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s sin sesión: %d", m, rec.Code)
		}
	}
}

// Cuando YouTube rechaza las cookies, el panel y la tarjeta de la fuente lo dicen; sin
// cookies no hay nada que rechazar.
func TestCookiesRechazadasSeVenEnElPanel(t *testing.T) {
	rechazadas := true
	srv, _ := newTestServer(t, func(c *Config) {
		c.CookiesRejected = func(context.Context) bool { return rechazadas }
	})
	cookies := login(t, srv)
	if dto := estadoCookies(t, do(t, srv, cookies, http.MethodGet, "/api/url-source/cookies", "")); dto.Rejected {
		t.Error("sin cookies no puede haber rechazo")
	}
	subirLogo(t, srv, cookies, "/api/url-source/cookies", "cookies.txt", []byte(cookiesValidas))
	if dto := estadoCookies(t, do(t, srv, cookies, http.MethodGet, "/api/url-source/cookies", "")); !dto.Rejected {
		t.Error("rejected = false")
	}
	var fuente urlSourceDTO
	json.Unmarshal(do(t, srv, cookies, http.MethodGet, "/api/url-source", "").Body.Bytes(), &fuente)
	if !fuente.Tools.YouTubeCookiesRejected {
		t.Error("tools.youtube_cookies_rejected = false")
	}
	rechazadas = false
	if dto := estadoCookies(t, do(t, srv, cookies, http.MethodGet, "/api/url-source/cookies", "")); dto.Rejected {
		t.Error("rejected = true con cookies aceptadas")
	}
}
