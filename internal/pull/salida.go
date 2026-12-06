package pull

import (
	"context"
	"time"

	"github.com/aprendomx/splitstream/internal/relay"
)

// salida es el único camino hacia el motor: cose los timestamps (timeline), los reparte a
// ritmo real (pacer) y los entrega. La comparten los reels y el directo, porque los
// destinos tienen que ver un solo publisher cuyo tiempo nunca retrocede. No es segura para
// uso concurrente: la usa una sola goroutine a la vez (el reproductor de reels mientras
// suena; el supervisor después de que el reproductor haya terminado).
type salida struct {
	eng    Engine
	tl     timeline
	pc     *pacer
	espera *time.Timer
}

func newSalida(eng Engine, now func() time.Time) *salida {
	t := time.NewTimer(time.Hour)
	t.Stop()
	return &salida{eng: eng, pc: newPacer(now), espera: t}
}

// segmento avisa de que los próximos mensajes vienen de un proceso nuevo.
func (o *salida) segmento() { o.tl.newSegment() }

// enviar cose m, espera a que le toque y lo entrega al motor. Devuelve ok=false sin
// entregarlo si ctx se cancela o, mientras espera, llega por preempt un regreso a una
// fuente de más prioridad (que se devuelve en c). preempt puede ser nil.
func (o *salida) enviar(ctx context.Context, m *relay.Message, preempt <-chan candidate) (c *candidate, ok bool) {
	m.Timestamp = o.tl.mapTS(m.Timestamp)
	if d := o.pc.delay(m.Timestamp); d > 0 {
		o.espera.Reset(d)
		select {
		case <-ctx.Done():
			o.espera.Stop()
			return nil, false
		case r := <-preempt:
			o.espera.Stop()
			return &r, false
		case <-o.espera.C:
		}
	}
	o.eng.OnMessage(m)
	return nil, true
}
