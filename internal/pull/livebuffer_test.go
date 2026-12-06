package pull

import (
	"testing"
	"time"

	"github.com/aprendomx/splitstream/internal/relay"
)

func msgVideo(ts uint32, key bool) *relay.Message {
	return &relay.Message{Kind: relay.KindVideo, Timestamp: ts, IsKeyframe: key, Payload: []byte{1}}
}

func msgAudio(ts uint32) *relay.Message {
	return &relay.Message{Kind: relay.KindAudio, Timestamp: ts, Payload: []byte{2}}
}

// llenarBuffer empuja las cabeceras y, hasta hasta ms, un vídeo cada 40 ms (keyframe cada
// 2 s) y un audio cada 20 ms, desde desde ms.
func llenarBuffer(b *liveBuffer, desde, hasta uint32) {
	b.push(&relay.Message{Kind: relay.KindVideo, IsKeyframe: true, IsSeqHeader: true, Payload: []byte{9}})
	b.push(&relay.Message{Kind: relay.KindAudio, IsSeqHeader: true, Payload: []byte{8}})
	for ts := desde; ts <= hasta; ts += 20 {
		b.push(msgAudio(ts))
		if ts%40 == 0 {
			b.push(msgVideo(ts, ts%2000 == 0))
		}
	}
}

func TestLiveBufferDesdeElKeyframeAnterior(t *testing.T) {
	b := newLiveBuffer(time60())
	llenarBuffer(b, 0, 6000)
	out := b.from(5100)
	if len(out) < 3 {
		t.Fatalf("salida demasiado corta: %d", len(out))
	}
	if !out[0].IsSeqHeader || out[0].Kind != relay.KindVideo || !out[1].IsSeqHeader || out[1].Kind != relay.KindAudio {
		t.Fatal("debe empezar con los sequence headers de vídeo y audio")
	}
	if k := out[2]; k.Kind != relay.KindVideo || !k.IsKeyframe || k.Timestamp != 4000 {
		t.Fatalf("tercer mensaje = %+v, quiero el keyframe de 4000", k)
	}
	if out[len(out)-1].Timestamp != 6000 {
		t.Fatal("debe incluir todo hasta lo último")
	}
	if again := b.from(5100); len(again) != 0 {
		t.Fatal("from debe vaciar el búfer")
	}
}

func TestLiveBufferSinKeyframeAnteriorUsaElMasAntiguo(t *testing.T) {
	b := newLiveBuffer(time60())
	llenarBuffer(b, 2000, 5000)
	out := b.from(100)
	if len(out) < 3 || out[2].Timestamp != 2000 || !out[2].IsKeyframe {
		t.Fatalf("debe empezar en el keyframe de 2000: %+v", out[2])
	}
}

func TestLiveBufferDescartaLoViejo(t *testing.T) {
	b := newLiveBuffer(3 * time.Second)
	maxLen := 0
	for ts := uint32(0); ts <= 20000; ts += 20 {
		llenarMensaje(b, ts)
		if n := len(b.msgs); n > maxLen {
			maxLen = n
		}
	}
	// 3 s + hasta 2 s del keyframe previo = 5 s de audio (250) y vídeo (125), con margen.
	if maxLen > 400 {
		t.Fatalf("el búfer creció hasta %d mensajes", maxLen)
	}
}

func TestLiveBufferConservaDesdeElKeyframeAnteriorAlLimite(t *testing.T) {
	b := newLiveBuffer(3 * time.Second)
	b.push(&relay.Message{Kind: relay.KindVideo, IsKeyframe: true, IsSeqHeader: true})
	b.push(&relay.Message{Kind: relay.KindAudio, IsSeqHeader: true})
	for ts := uint32(0); ts <= 20000; ts += 20 {
		llenarMensaje(b, ts)
	}
	out := b.from(0) // sin keyframe ≤ 0 que sobreviva: el más antiguo guardado
	if len(out) < 3 || out[2].Timestamp != 16000 || !out[2].IsKeyframe {
		t.Fatalf("lo más antiguo guardado debía ser el keyframe de 16000: %+v", out[2])
	}
}

func llenarMensaje(b *liveBuffer, ts uint32) {
	b.push(msgAudio(ts))
	if ts%40 == 0 {
		b.push(msgVideo(ts, ts%2000 == 0))
	}
}

func time60() time.Duration { return 60 * time.Second }

func TestBufferKeep(t *testing.T) {
	if got := bufferKeep(2*time.Second, 2*time.Second); got != 6*time.Second {
		t.Fatalf("bufferKeep = %v, quiero 6s", got)
	}
	if got := bufferKeep(0, 0); got != 3*time.Second {
		t.Fatalf("bufferKeep mínimo = %v, quiero 3s", got)
	}
}
