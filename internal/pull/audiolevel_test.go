package pull

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aprendomx/splitstream/internal/relay"
)

func TestLevelParser(t *testing.T) {
	entrada := "[Parsed_ametadata_3 @ 0x6000] frame:0    pts:0       pts_time:0\n" +
		"[Parsed_ametadata_3 @ 0x6000] lavfi.astats.Overall.RMS_level=-inf\n" +
		"[Parsed_ametadata_3 @ 0x6000] frame:1    pts:4800    pts_time:0.1\n" +
		"[Parsed_ametadata_3 @ 0x6000] lavfi.astats.Overall.RMS_level=-23.456789\n" +
		"[http @ 0x1] Server returned 404 Not Found\n" +
		"[Parsed_ametadata_3 @ 0x6000] frame:2    pts:9600    pts_time:3601.25\n" +
		"[Parsed_ametadata_3 @ 0x6000] lavfi.astats.Overall.RMS_level=-3.1\n"
	// Trozos de tamaños que parten líneas y números por la mitad.
	for _, trozo := range []int{1, 7, 33, 1000} {
		var got []AudioLevel
		tail := &tailBuffer{max: 2048}
		p := &levelParser{on: func(l AudioLevel) { got = append(got, l) }, tail: tail}
		for i := 0; i < len(entrada); i += trozo {
			fin := min(i+trozo, len(entrada))
			if n, err := p.Write([]byte(entrada[i:fin])); err != nil || n != fin-i {
				t.Fatalf("Write = %d, %v", n, err)
			}
		}
		if len(got) != 3 {
			t.Fatalf("trozo %d: %d mediciones, quería 3: %+v", trozo, len(got), got)
		}
		if got[0].PTS != 0 || !math.IsInf(got[0].RMSdB, -1) {
			t.Errorf("trozo %d: primera = %+v", trozo, got[0])
		}
		if got[1].PTS != 100*time.Millisecond || math.Abs(got[1].RMSdB+23.456789) > 1e-9 {
			t.Errorf("trozo %d: segunda = %+v", trozo, got[1])
		}
		if got[2].PTS != 3601250*time.Millisecond || got[2].RMSdB != -3.1 {
			t.Errorf("trozo %d: tercera = %+v", trozo, got[2])
		}
		if s := strings.TrimSpace(tail.String()); s != "[http @ 0x1] Server returned 404 Not Found" {
			t.Errorf("trozo %d: tail = %q", trozo, s)
		}
	}
}

func TestPtsToFLV(t *testing.T) {
	// Con -copyts los dos relojes empiezan lejos de cero y coinciden.
	if got := ptsToFLV(3601200*time.Millisecond, 3601200*time.Millisecond, 3601200); got != 3601200 {
		t.Errorf("ancla copyts = %d", got)
	}
	if got := ptsToFLV(3604700*time.Millisecond, 3601200*time.Millisecond, 3601200); got != 3604700 {
		t.Errorf("posterior copyts = %d, quería 3604700", got)
	}
	// Con una entrada la medición empieza en 0,05 s y el FLV en 0.
	if got := ptsToFLV(50*time.Millisecond, 50*time.Millisecond, 0); got != 0 {
		t.Errorf("ancla una entrada = %d", got)
	}
	if got := ptsToFLV(3050*time.Millisecond, 50*time.Millisecond, 0); got != 3000 {
		t.Errorf("posterior una entrada = %d, quería 3000", got)
	}
	// Antes del ancla no se da la vuelta: se queda en el ancla.
	if got := ptsToFLV(10*time.Millisecond, 50*time.Millisecond, 20); got != 20 {
		t.Errorf("anterior al ancla = %d, quería 20", got)
	}
}

func TestArgsMideAudio(t *testing.T) {
	join := func(a []string) string { return " " + strings.Join(a, " ") + " " }
	salida := " -map %s -af aresample=48000,asetnsamples=n=4800:p=0,astats=metadata=1:reset=1," +
		"ametadata=print:key=lavfi.astats.Overall.RMS_level -f null - "
	una := join(FFmpeg{}.args(OpenSpec{Media: "https://x/v.m3u8", OnAudioLevel: func(AudioLevel) {}}))
	if !strings.HasSuffix(una, " -f flv pipe:1"+strings.Replace(salida, "%s", "0:a:0", 1)) {
		t.Errorf("una entrada:%s", una)
	}
	dos := join(FFmpeg{}.args(OpenSpec{Media: "https://x/v.m3u8", Audio: "https://x/a.m3u8", OnAudioLevel: func(AudioLevel) {}}))
	if !strings.HasSuffix(dos, " -f flv pipe:1"+strings.Replace(salida, "%s", "1:a:0", 1)) {
		t.Errorf("dos entradas:%s", dos)
	}
	for _, a := range []string{una, dos} {
		for _, quiero := range []string{" -loglevel info ", " -nostats "} {
			if !strings.Contains(a, quiero) {
				t.Errorf("falta %q en%s", quiero, a)
			}
		}
		if strings.Contains(a, " -loglevel error ") {
			t.Errorf("sigue en loglevel error:%s", a)
		}
	}
	// Sin medición, los args no cambian.
	sin := join(FFmpeg{}.args(OpenSpec{Media: "https://x/v.m3u8"}))
	if strings.Contains(sin, "astats") || strings.Contains(sin, "-nostats") || !strings.Contains(sin, " -loglevel error ") {
		t.Errorf("sin medición:%s", sin)
	}
}

// TestMedicionDetectaElInicioDelAudio: 3 s de silencio digital y luego un tono. El primer
// nivel por encima de -50 dB, llevado al reloj FLV con ptsToFLV, tiene que caer donde el
// FLV de salida trae el primer audio no silencioso.
func TestMedicionDetectaElInicioDelAudio(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg no está instalado")
	}
	genArgs := func(extra ...string) []string {
		return append([]string{"-v", "error",
			"-f", "lavfi", "-i", "testsrc2=size=320x240:rate=30",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000,volume=enable='lt(t,3)':volume=0",
			"-t", "8"}, extra...)
	}
	genera := func(t *testing.T, args []string) {
		t.Helper()
		if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
			t.Skipf("ffmpeg no pudo generar la muestra: %v\n%s", err, out)
		}
	}

	casos := []struct {
		nombre string
		spec   func(t *testing.T) OpenSpec
	}{
		{"una_entrada", func(t *testing.T) OpenSpec {
			f := filepath.Join(t.TempDir(), "m.mp4")
			genera(t, genArgs("-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-c:a", "aac", f))
			return OpenSpec{Media: f}
		}},
		{"dos_entradas_copyts", func(t *testing.T) OpenSpec {
			dir := t.TempDir()
			genera(t, genArgs("-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "60", "-c:a", "aac",
				"-map", "0:v", "-map", "1:a", "-output_ts_offset", "3600", "-f", "hls", "-hls_time", "2",
				"-hls_playlist_type", "vod", "-hls_segment_type", "fmp4", "-var_stream_map", "v:0 a:0",
				filepath.Join(dir, "out_%v.m3u8")))
			srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
			t.Cleanup(srv.Close)
			return OpenSpec{Media: srv.URL + "/out_0.m3u8", Audio: srv.URL + "/out_1.m3u8"}
		}},
	}
	for _, c := range casos {
		t.Run(c.nombre, func(t *testing.T) {
			spec := c.spec(t)
			var mu sync.Mutex
			var niveles []AudioLevel
			spec.OnAudioLevel = func(l AudioLevel) {
				mu.Lock()
				niveles = append(niveles, l)
				mu.Unlock()
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			stream, wait, err := FFmpeg{}.Open(ctx, spec)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = wait() }()
			d := newDemuxer(stream)
			var primerTS int64 = -1
			var primerAudio int64 = -1
			var audios []uint32
			for {
				m, err := d.next()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				if m.IsSeqHeader || (m.Kind != relay.KindAudio && m.Kind != relay.KindVideo) {
					continue
				}
				if primerTS < 0 {
					primerTS = int64(m.Timestamp)
				}
				if m.Kind == relay.KindAudio {
					if primerAudio < 0 {
						primerAudio = int64(m.Timestamp)
					}
					audios = append(audios, m.Timestamp)
				}
			}
			if err := wait(); err != nil {
				t.Fatalf("ffmpeg: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(niveles) < 50 {
				t.Fatalf("solo %d mediciones en 8 s", len(niveles))
			}
			// Primer frame de audio con tono en la salida: timestamp >= 3000 ms rebasado.
			var real int64 = -1
			for _, ts := range audios {
				if int64(ts)-primerTS >= 3000 {
					real = int64(ts)
					break
				}
			}
			if real < 0 {
				t.Fatal("no hay audio después de los 3 s")
			}
			var medido int64 = -1
			for _, l := range niveles {
				if l.RMSdB > -50 {
					medido = int64(ptsToFLV(l.PTS, niveles[0].PTS, uint32(primerAudio)))
					break
				}
			}
			if medido < 0 {
				t.Fatalf("ninguna medición pasó de -50 dB: %+v", niveles[:5])
			}
			t.Logf("medido=%d ms real=%d ms (primer pts=%v, primer audio FLV=%d, primer ts=%d)",
				medido, real, niveles[0].PTS, primerAudio, primerTS)
			if dif := medido - real; dif < -150 || dif > 150 {
				t.Errorf("la medición cae a %d ms del audio real (medido %d, real %d); tolerancia 150", dif, medido, real)
			}
		})
	}
}
