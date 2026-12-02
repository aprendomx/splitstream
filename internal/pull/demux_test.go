package pull

import (
	"bytes"
	"errors"
	"io"
	"os/exec"
	"testing"

	"github.com/aprendomx/splitstream/internal/relay"
)

func TestDemuxerEntregaLosMensajesComoLaIngestaRTMP(t *testing.T) {
	d := newDemuxer(bytes.NewReader(flvBytes(31)))

	quiero := []struct {
		kind      relay.Kind
		seq, key  bool
		timestamp uint32
	}{
		{relay.KindMeta, false, false, 0},
		{relay.KindVideo, true, true, 0},
		{relay.KindAudio, true, false, 0},
		{relay.KindVideo, false, true, 0}, // frame 0: keyframe
		{relay.KindAudio, false, false, 0},
		{relay.KindVideo, false, false, 33},
	}
	for i, q := range quiero {
		m, err := d.next()
		if err != nil {
			t.Fatalf("mensaje %d: %v", i, err)
		}
		if m.Kind != q.kind || m.IsSeqHeader != q.seq || m.IsKeyframe != q.key || m.Timestamp != q.timestamp {
			t.Errorf("mensaje %d = {%v seq=%v key=%v ts=%d}, quería {%v seq=%v key=%v ts=%d}",
				i, m.Kind, m.IsSeqHeader, m.IsKeyframe, m.Timestamp, q.kind, q.seq, q.key, q.timestamp)
		}
	}
	n := len(quiero)
	for {
		_, err := d.next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
	if total := 3 + 31*2; n != total {
		t.Errorf("leyó %d mensajes, quería %d", n, total)
	}
}

func TestDemuxerTimestampExtendido(t *testing.T) {
	var b bytes.Buffer
	w := newFLVWriter(&b)
	const ts = 0x01ABCDEF // usa el byte de extensión
	_ = w.frame(0, ts)
	m, err := newDemuxer(&b).next()
	if err != nil {
		t.Fatal(err)
	}
	if m.Timestamp != ts {
		t.Errorf("ts = %#x, quería %#x", m.Timestamp, ts)
	}
}

func TestDemuxerRechazaLoQueNoEsFLV(t *testing.T) {
	_, err := newDemuxer(bytes.NewReader([]byte("HTTP/1.1 403 Forbidden\r\n"))).next()
	if !errors.Is(err, errNotFLV) {
		t.Errorf("err = %v, quería errNotFLV", err)
	}
}

func TestDemuxerTagTruncadoEsFin(t *testing.T) {
	data := flvBytes(5)
	_, err := drain(newDemuxer(bytes.NewReader(data[:len(data)-7])))
	if !errors.Is(err, io.EOF) {
		t.Errorf("err = %v, quería io.EOF", err)
	}
}

func TestDemuxerRechazaTagGigante(t *testing.T) {
	var b bytes.Buffer
	newFLVWriter(&b)
	b.Write([]byte{tagVideo, 0xff, 0xff, 0xff, 0, 0, 0, 0, 0, 0, 0})
	_, err := newDemuxer(&b).next()
	if err == nil || errors.Is(err, io.EOF) {
		t.Errorf("err = %v, quería un error de flujo corrupto", err)
	}
}

// TestDemuxerConFFmpegReal lee lo que ffmpeg escribe de verdad, que es lo que el
// supervisor va a recibir: el preámbulo primero y keyframes marcados.
func TestDemuxerConFFmpegReal(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg no está instalado")
	}
	out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=320x240:rate=30",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", "2", "-c:v", "libx264", "-g", "30", "-pix_fmt", "yuv420p", "-c:a", "aac",
		"-f", "flv", "pipe:1").Output()
	if err != nil {
		t.Skipf("ffmpeg no pudo generar la muestra: %v", err)
	}
	msgs, err := drain(newDemuxer(bytes.NewReader(out)))
	if !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if len(msgs) < 3 || msgs[0].Kind != relay.KindMeta {
		t.Fatalf("el primer mensaje no es el onMetaData")
	}
	var vseq, aseq, keys int
	for _, m := range msgs {
		switch {
		case m.Kind == relay.KindVideo && m.IsSeqHeader:
			vseq++
		case m.Kind == relay.KindAudio && m.IsSeqHeader:
			aseq++
		case m.Kind == relay.KindVideo && m.IsKeyframe:
			keys++
		}
	}
	if vseq != 1 || aseq != 1 || keys < 2 {
		t.Errorf("seq video=%d audio=%d keyframes=%d; quería 1, 1 y al menos 2", vseq, aseq, keys)
	}
}

func drain(d *demuxer) ([]*relay.Message, error) {
	var out []*relay.Message
	for {
		m, err := d.next()
		if err != nil {
			return out, err
		}
		out = append(out, m)
	}
}
