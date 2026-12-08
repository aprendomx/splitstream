package pull

import (
	"time"

	"github.com/aprendomx/splitstream/internal/relay"
)

// bufferKeep es cuánto directo hay que retener mientras se espera el audio: lo que tarda
// en llegar un keyframe, lo que hay que oír de forma sostenida y 2 s de margen. Mínimo 3 s.
func bufferKeep(keyframe, min time.Duration) time.Duration {
	return max(keyframe+min+2*time.Second, 3*time.Second)
}

// liveBuffer guarda los últimos segundos del directo mientras se espera el audio, para que
// el segmento en vivo pueda arrancar un poco antes del inicio del audio, en un keyframe.
// No es seguro para uso concurrente: lo usa solo el supervisor.
type liveBuffer struct {
	keep     time.Duration
	videoSeq *relay.Message
	audioSeq *relay.Message
	msgs     []*relay.Message
}

func newLiveBuffer(keep time.Duration) *liveBuffer {
	return &liveBuffer{keep: keep}
}

func esKeyframe(m *relay.Message) bool {
	return m.Kind == relay.KindVideo && m.IsKeyframe && !m.IsSeqHeader
}

// push guarda m y descarta lo que queda antes del último keyframe anterior a
// (timestamp de m − keep), de modo que la memoria queda acotada.
func (b *liveBuffer) push(m *relay.Message) {
	if m.IsSeqHeader {
		switch m.Kind {
		case relay.KindVideo:
			b.videoSeq = m
		case relay.KindAudio:
			b.audioSeq = m
		}
		return
	}
	b.msgs = append(b.msgs, m)

	limite := int64(m.Timestamp) - b.keep.Milliseconds()
	if limite <= 0 {
		return
	}
	corte := -1
	for i, x := range b.msgs {
		if int64(x.Timestamp) > limite {
			break
		}
		if esKeyframe(x) {
			corte = i
		}
	}
	if corte > 0 {
		// Copia para soltar la referencia a los mensajes descartados.
		b.msgs = append(b.msgs[:0:0], b.msgs[corte:]...)
	}
}

// from devuelve los últimos sequence headers de vídeo y audio seguidos de todo lo guardado
// desde el keyframe de vídeo más reciente con timestamp <= ts (o el más antiguo guardado si
// no hay ninguno anterior), y vacía el búfer. Sin ningún keyframe devuelve solo los
// sequence headers y lo guardado tal cual.
func (b *liveBuffer) from(ts uint32) []*relay.Message {
	inicio, primero := -1, -1
	for i, x := range b.msgs {
		if !esKeyframe(x) {
			continue
		}
		if primero < 0 {
			primero = i
		}
		if x.Timestamp <= ts {
			inicio = i
		}
	}
	if inicio < 0 {
		inicio = max(primero, 0)
	}
	out := make([]*relay.Message, 0, 2+len(b.msgs)-inicio)
	if b.videoSeq != nil {
		out = append(out, b.videoSeq)
	}
	if b.audioSeq != nil {
		out = append(out, b.audioSeq)
	}
	out = append(out, b.msgs[inicio:]...)
	b.videoSeq, b.audioSeq, b.msgs = nil, nil, nil
	return out
}
