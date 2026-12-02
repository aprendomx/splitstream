package pull

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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
	stream, wait, err := FFmpeg{}.Open(ctx, srv.URL+"/out_0.m3u8", srv.URL+"/audio_tarde.m3u8")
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
