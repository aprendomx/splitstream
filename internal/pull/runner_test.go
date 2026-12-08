package pull

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aprendomx/splitstream/internal/relay"
)

// TestFFmpegJuntaVideoYAudioSeparadosSincronizados reproduce cómo sirve YouTube muchos
// directos: un HLS con el video y otro con el audio, sin formato combinado. Además el
// manifiesto de audio empieza un segmento (2 s) más tarde que el de video, como pasa al
// entrar a un directo. El audio tiene que salir 2 s después del video, no en el mismo
// instante: si saliera junto, iría adelantado esos 2 s.
func TestFFmpegJuntaVideoYAudioSeparadosSincronizados(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg no está instalado")
	}
	dir := t.TempDir()
	gen := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "testsrc2=size=320x240:rate=30",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", "8", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "60", "-c:a", "aac",
		"-map", "0:v", "-map", "1:a", "-f", "hls", "-hls_time", "2", "-hls_playlist_type", "vod",
		"-hls_segment_type", "fmp4", "-var_stream_map", "v:0 a:0", filepath.Join(dir, "out_%v.m3u8"))
	if out, err := gen.CombinedOutput(); err != nil {
		t.Skipf("ffmpeg no pudo generar la muestra: %v\n%s", err, out)
	}
	audio, err := os.ReadFile(filepath.Join(dir, "out_1.m3u8"))
	if err != nil {
		t.Fatal(err)
	}
	// Quitar el primer segmento del manifiesto de audio.
	primero := regexp.MustCompile(`#EXTINF:[^\n]*\n[^\n]*\n`).FindIndex(audio)
	audio = append(audio[:primero[0]:primero[0]], audio[primero[1]:]...)
	if err := os.WriteFile(filepath.Join(dir, "audio_tarde.m3u8"), audio, 0o644); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream, wait, err := FFmpeg{}.Open(ctx, OpenSpec{Media: srv.URL + "/out_0.m3u8", Audio: srv.URL + "/audio_tarde.m3u8"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wait() }()
	d := newDemuxer(stream)
	var primerVideo, primerAudio int64 = -1, -1
	var videos, audios int
	for {
		m, err := d.next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if m.IsSeqHeader {
			continue
		}
		switch m.Kind {
		case relay.KindVideo:
			videos++
			if primerVideo < 0 {
				primerVideo = int64(m.Timestamp)
			}
		case relay.KindAudio:
			audios++
			if primerAudio < 0 {
				primerAudio = int64(m.Timestamp)
			}
		}
	}
	if err := wait(); err != nil {
		t.Fatalf("ffmpeg: %v", err)
	}
	if videos < 200 || audios < 200 {
		t.Fatalf("frames de video=%d audio=%d: no se juntaron las dos entradas", videos, audios)
	}
	if desfase := primerAudio - primerVideo; desfase < 1900 || desfase > 2100 {
		t.Errorf("el audio empieza %d ms después del video, quería ~2000: se perdió la sincronía", desfase)
	}
}

func TestArgsCopiaYRecodificacion(t *testing.T) {
	join := func(a []string) string { return " " + strings.Join(a, " ") + " " }

	copia := join(FFmpeg{}.args(OpenSpec{Media: "https://x/v.m3u8"}))
	for _, quiero := range []string{" -c copy ", " -map 0:a:0? ", " -rw_timeout 15000000 -i https://x/v.m3u8 "} {
		if !strings.Contains(copia, quiero) {
			t.Errorf("copia: falta %q en%s", quiero, copia)
		}
	}
	if strings.Contains(copia, "-copyts") {
		t.Errorf("con una sola entrada no hace falta -copyts:%s", copia)
	}

	rec := join(FFmpeg{Encoder: "libx264"}.args(OpenSpec{Media: "https://x/v.m3u8", Audio: "https://x/a.m3u8",
		Encode: &Encode{Kbps: 6800, KeyframeSeconds: 2, MaxHeight: 720}}))
	for _, quiero := range []string{
		" -copyts ", " -map 1:a:0 ", " -c:v libx264 ", " -b:v 6800k -maxrate 6800k -bufsize 13600k ",
		" -force_key_frames expr:gte(t,n_forced*2) ", " -c:a copy ", " -sc_threshold 0 ", " -nal-hrd cbr ",
		" -vf scale=-2:'min(ih,720)' ",
	} {
		if !strings.Contains(rec, quiero) {
			t.Errorf("recodificación: falta %q en%s", quiero, rec)
		}
	}
	if strings.Contains(rec, " -c copy ") {
		t.Errorf("recodificando no debe copiar el video:%s", rec)
	}
	vt := join(FFmpeg{Encoder: "h264_videotoolbox"}.args(OpenSpec{Media: "https://x/v.m3u8", Encode: &Encode{Kbps: 4500}}))
	if !strings.Contains(vt, " -realtime 1 ") || strings.Contains(vt, "-tune") || strings.Contains(vt, "scale=") {
		t.Errorf("videotoolbox:%s", vt)
	}
}

// TestRecodificarDejaFotogramasClaveCada2s: la fuente trae un fotograma clave cada 5 s,
// como el directo de Gobierno de México. Recodificando, tienen que salir cada 2 s, que es
// lo que pide YouTube (4 como máximo), y reescalado a la altura máxima.
func TestRecodificarDejaFotogramasClaveCada2s(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg no está instalado")
	}
	dir := t.TempDir()
	gen := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=30",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", "11", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-g", "150", "-keyint_min", "150", "-sc_threshold", "0", "-c:a", "aac",
		"-f", "hls", "-hls_time", "5", "-hls_playlist_type", "vod", filepath.Join(dir, "gop5.m3u8"))
	if out, err := gen.CombinedOutput(); err != nil {
		t.Skipf("ffmpeg no pudo generar la muestra: %v\n%s", err, out)
	}
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	stream, wait, err := FFmpeg{Encoder: "libx264"}.Open(ctx, OpenSpec{Media: srv.URL + "/gop5.m3u8",
		Encode: &Encode{Kbps: 1500, KeyframeSeconds: 2, MaxHeight: 240}})
	if err != nil {
		t.Fatal(err)
	}
	d := newDemuxer(stream)
	var claves []uint32
	var avcC []byte
	for {
		m, err := d.next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if m.Kind != relay.KindVideo {
			continue
		}
		if m.IsSeqHeader {
			avcC = m.Payload
			continue
		}
		if m.IsKeyframe {
			claves = append(claves, m.Timestamp)
		}
	}
	if err := wait(); err != nil {
		t.Fatalf("ffmpeg: %v", err)
	}
	if len(claves) < 5 {
		t.Fatalf("fotogramas clave en 11 s: %v; quería uno cada 2 s", claves)
	}
	// El último puede ser el cierre del archivo de prueba; en un directo no hay cierre.
	for i := 1; i < len(claves)-1; i++ {
		if gap := claves[i] - claves[i-1]; gap < 1900 || gap > 2100 {
			t.Errorf("fotogramas clave a %v: hay uno a %d ms del anterior, quería ~2000", claves, gap)
			break
		}
	}
	if avcC == nil {
		t.Fatal("no llegó el sequence header de video")
	}
}

// TestRecodificarMantieneElBitrateConImagenQuieta: una escena quieta (una mañanera con
// poco movimiento) no necesita bits, y un codificador que no rellena entrega muy por
// debajo de lo pedido; YouTube avisa entonces de que el bitrate va bajo. Con el
// codificador por defecto el video tiene que salir cerca del bitrate pedido.
func TestRecodificarMantieneElBitrateConImagenQuieta(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg no está instalado")
	}
	dir := t.TempDir()
	gen := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "smptebars=size=640x360:rate=30",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", "8", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "60", "-c:a", "aac",
		"-f", "hls", "-hls_time", "2", "-hls_playlist_type", "vod", filepath.Join(dir, "quieta.m3u8"))
	if out, err := gen.CombinedOutput(); err != nil {
		t.Skipf("ffmpeg no pudo generar la muestra: %v\n%s", err, out)
	}
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	const kbps = 2000
	stream, wait, err := FFmpeg{}.Open(ctx, OpenSpec{Media: srv.URL + "/quieta.m3u8", Encode: &Encode{Kbps: kbps, KeyframeSeconds: 2}})
	if err != nil {
		t.Fatal(err)
	}
	d := newDemuxer(stream)
	var bytes int
	var primero, ultimo int64 = -1, -1
	for {
		m, err := d.next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if m.Kind != relay.KindVideo || m.IsSeqHeader {
			continue
		}
		bytes += len(m.Payload)
		if primero < 0 {
			primero = int64(m.Timestamp)
		}
		ultimo = int64(m.Timestamp)
	}
	if err := wait(); err != nil {
		t.Fatalf("ffmpeg: %v", err)
	}
	if ultimo <= primero {
		t.Fatal("no salió video")
	}
	got := bytes * 8 / int(ultimo-primero) // bits por ms = kbps
	if got < kbps*80/100 {
		t.Errorf("con la imagen quieta salieron %d kbps de %d pedidos: el codificador no rellena", got, kbps)
	}
}

func TestFixedSize(t *testing.T) {
	for _, c := range []struct{ maxH, w, h int }{
		{1080, 1920, 1080}, {720, 1280, 720}, {0, 1920, 1080}, {480, 854, 480}, {2160, 3840, 2160},
	} {
		if w, h := FixedSize(c.maxH); w != c.w || h != c.h {
			t.Errorf("FixedSize(%d) = %dx%d, quería %dx%d", c.maxH, w, h, c.w, c.h)
		}
	}
}

func TestArgsFormatoFijo(t *testing.T) {
	join := func(a []string) string { return " " + strings.Join(a, " ") + " " }
	got := join(FFmpeg{Encoder: "libx264"}.args(OpenSpec{Media: "https://x/v.m3u8",
		Encode: &Encode{Kbps: 6800, KeyframeSeconds: 2, MaxHeight: 1080, Fixed: true}}))
	for _, quiero := range []string{
		"scale=1920:1080:force_original_aspect_ratio=decrease", "pad=1920:1080", "fps=30",
		" -c:a aac ", " -b:a 160k ", " -ar 48000 ", " -ac 2 ",
		" -colorspace bt709 ", " -color_primaries bt709 ", " -color_trc bt709 ", " -color_range tv ",
		" -level:v 4.1 ",
	} {
		if !strings.Contains(got, quiero) {
			t.Errorf("formato fijo: falta %q en%s", quiero, got)
		}
	}
	for _, noQuiero := range []string{" -c:a copy ", "min(ih,"} {
		if strings.Contains(got, noQuiero) {
			t.Errorf("formato fijo: sobra %q en%s", noQuiero, got)
		}
	}
	for maxH, nivel := range map[int]string{720: "4.1", 1440: "5.0", 2160: "5.1"} {
		g := join(FFmpeg{}.args(OpenSpec{Media: "https://x/v.m3u8", Encode: &Encode{Kbps: 6800, MaxHeight: maxH, Fixed: true}}))
		if !strings.Contains(g, " -level:v "+nivel+" ") {
			t.Errorf("altura %d: quería nivel %s en%s", maxH, nivel, g)
		}
	}
	// Con directo en formato fijo se conserva -copyts con dos entradas.
	dos := join(FFmpeg{}.args(OpenSpec{Media: "https://x/v.m3u8", Audio: "https://x/a.m3u8",
		Encode: &Encode{Kbps: 6800, Fixed: true}}))
	if !strings.Contains(dos, " -copyts ") || !strings.Contains(dos, " -rw_timeout 15000000 -i https://x/v.m3u8 ") {
		t.Errorf("formato fijo sin reel debe conservar -copyts y la entrada:%s", dos)
	}
}

func TestArgsReel(t *testing.T) {
	join := func(a []string) string { return " " + strings.Join(a, " ") + " " }
	enc := &Encode{Kbps: 6800, KeyframeSeconds: 2, MaxHeight: 1080, Fixed: true}

	con := join(FFmpeg{Encoder: "libx264"}.args(OpenSpec{Media: "/tmp/reel.mp4", Reel: true, Encode: enc}))
	for _, quiero := range []string{
		" -i /tmp/reel.mp4 ", "boxblur", "overlay=(W-w)/2:(H-h)/2", "1920:1080", "fps=30",
		" -map 0:a:0 ", " -c:a aac ", " -level:v 4.1 ", " -c:v libx264 ",
	} {
		if !strings.Contains(con, quiero) {
			t.Errorf("reel: falta %q en%s", quiero, con)
		}
	}
	for _, noQuiero := range []string{"-rw_timeout", "-copyts", " -re ", "anullsrc", "-shortest", " -vf "} {
		if strings.Contains(con, noQuiero) {
			t.Errorf("reel con audio: sobra %q en%s", noQuiero, con)
		}
	}

	mudo := join(FFmpeg{}.args(OpenSpec{Media: "/tmp/reel.mp4", Reel: true, ReelSilent: true, Encode: enc}))
	for _, quiero := range []string{" -f lavfi -i anullsrc=r=48000:cl=stereo ", " -map 1:a:0 ", " -shortest "} {
		if !strings.Contains(mudo, quiero) {
			t.Errorf("reel mudo: falta %q en%s", quiero, mudo)
		}
	}
	if strings.Contains(mudo, "0:a:0") || strings.Contains(mudo, "-rw_timeout") || strings.Contains(mudo, "-copyts") {
		t.Errorf("reel mudo:%s", mudo)
	}
}

// generarMuestra crea con lavfi un archivo de prueba; salta el test si ffmpeg falla.
func generarMuestra(t *testing.T, destino string, args ...string) {
	t.Helper()
	a := append([]string{"-v", "error", "-y"}, args...)
	a = append(a, destino)
	if out, err := exec.Command("ffmpeg", a...).CombinedOutput(); err != nil {
		t.Skipf("ffmpeg no pudo generar la muestra: %v\n%s", err, out)
	}
}

// cabeceras abre spec y devuelve los sequence headers de video y de audio.
func cabeceras(t *testing.T, spec OpenSpec) (video, audio []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	stream, wait, err := FFmpeg{}.Open(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	d := newDemuxer(stream)
	for video == nil || audio == nil {
		m, err := d.next()
		if err != nil {
			t.Fatalf("sin sequence headers (video=%v audio=%v): %v", video != nil, audio != nil, err)
		}
		if !m.IsSeqHeader {
			continue
		}
		switch m.Kind {
		case relay.KindVideo:
			video = append([]byte(nil), m.Payload...)
		case relay.KindAudio:
			audio = append([]byte(nil), m.Payload...)
		}
	}
	cancel()
	_ = wait()
	return video, audio
}

// TestCabecerasIgualesEntreReelYDirecto: el reel y el directo salen por la misma
// conexión RTMP de YouTube, que solo ve un sequence header. Si el SPS/PPS o el ASC
// difirieran, el cambio de uno a otro rompería el decodificador del espectador.
func TestCabecerasIgualesEntreReelYDirecto(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg no está instalado")
	}
	dir := t.TempDir()
	reel := filepath.Join(dir, "reel.mp4")
	generarMuestra(t, reel,
		"-f", "lavfi", "-i", "testsrc2=size=720x1280:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100",
		"-t", "2", "-ac", "1", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac")
	directo := filepath.Join(dir, "directo.mp4")
	generarMuestra(t, directo,
		"-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=60",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100",
		"-t", "2", "-ac", "2", "-c:v", "libx264", "-pix_fmt", "yuv420p",
		"-colorspace", "smpte170m", "-color_primaries", "smpte170m", "-color_trc", "smpte170m", "-c:a", "aac")

	enc := &Encode{Kbps: 3000, KeyframeSeconds: 2, MaxHeight: 720, Fixed: true}
	vReel, aReel := cabeceras(t, OpenSpec{Media: reel, Reel: true, Encode: enc})
	vDir, aDir := cabeceras(t, OpenSpec{Media: directo, Encode: enc})
	if !bytes.Equal(vReel, vDir) {
		t.Errorf("AVC sequence header distinto:\n reel   %x\n directo %x", vReel, vDir)
	}
	if !bytes.Equal(aReel, aDir) {
		t.Errorf("AAC sequence header distinto:\n reel   %x\n directo %x", aReel, aDir)
	}

	// Un reel sin audio (ReelSilent) también tiene que dar las mismas cabeceras.
	mudo := filepath.Join(dir, "mudo.mp4")
	generarMuestra(t, mudo, "-f", "lavfi", "-i", "testsrc2=size=720x1280:rate=25", "-t", "2",
		"-c:v", "libx264", "-pix_fmt", "yuv420p")
	vMudo, aMudo := cabeceras(t, OpenSpec{Media: mudo, Reel: true, ReelSilent: true, Encode: enc})
	if !bytes.Equal(vMudo, vDir) || !bytes.Equal(aMudo, aDir) {
		t.Errorf("reel mudo: cabeceras distintas (video %v, audio %v)", bytes.Equal(vMudo, vDir), bytes.Equal(aMudo, aDir))
	}
}

func TestHasAudio(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg no está instalado")
	}
	dir := t.TempDir()
	con := filepath.Join(dir, "con.mp4")
	generarMuestra(t, con, "-f", "lavfi", "-i", "testsrc2=size=160x120:rate=10",
		"-f", "lavfi", "-i", "sine=frequency=440", "-t", "1", "-c:v", "libx264", "-c:a", "aac")
	sin := filepath.Join(dir, "sin.mp4")
	generarMuestra(t, sin, "-f", "lavfi", "-i", "testsrc2=size=160x120:rate=10", "-t", "1", "-c:v", "libx264")
	ctx := context.Background()
	if !(FFmpeg{}).HasAudio(ctx, con) {
		t.Error("con audio: quería true")
	}
	if (FFmpeg{}).HasAudio(ctx, sin) {
		t.Error("sin audio: quería false")
	}
	if (FFmpeg{}).HasAudio(ctx, filepath.Join(dir, "no-existe.mp4")) {
		t.Error("inexistente: quería false")
	}
}
