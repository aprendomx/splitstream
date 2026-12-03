package pull

import (
	"testing"
	"time"
)

type reloj struct{ t time.Time }

func (r *reloj) now() time.Time         { return r.t }
func (r *reloj) avanza(d time.Duration) { r.t = r.t.Add(d) }

func TestPacerRepartaUnaRafagaARitmoReal(t *testing.T) {
	r := &reloj{t: time.Unix(1000, 0)}
	p := newPacer(r.now)
	if d := p.delay(0); d != 0 {
		t.Fatalf("el primer mensaje sale ya, no en %s", d)
	}
	// Llega de golpe un segmento: frames a 0, 33, 66… ms, todos en el mismo instante.
	if d := p.delay(33); d != 33*time.Millisecond {
		t.Errorf("delay(33) = %s, quería 33ms", d)
	}
	// 4 s por delante es más que maxAhead: no se espera, se rebasa.
	if d := p.delay(4000); d != 0 {
		t.Errorf("delay(4000) = %s; un salto de 4 s no debe congelar la salida", d)
	}
}

func TestPacerSiguePasoAPasoConElReloj(t *testing.T) {
	r := &reloj{t: time.Unix(1000, 0)}
	p := newPacer(r.now)
	p.delay(0)
	for ts := uint32(33); ts <= 3300; ts += 33 {
		d := p.delay(ts)
		if d != 33*time.Millisecond {
			t.Fatalf("ts=%d: delay = %s, quería 33ms", ts, d)
		}
		r.avanza(d) // el supervisor espera y lo manda
	}
}

func TestPacerAceptaElRetrasoEnVezDeRecuperarlo(t *testing.T) {
	r := &reloj{t: time.Unix(1000, 0)}
	p := newPacer(r.now)
	p.delay(0)
	// ffmpeg se atasca 5 s (o es un cambio de fuente) y luego llega lo siguiente.
	r.avanza(5 * time.Second)
	if d := p.delay(33); d != 0 {
		t.Fatalf("delay = %s, quería 0", d)
	}
	// Lo que sigue va a ritmo real desde ahí, sin intentar recuperar los 5 s.
	if d := p.delay(66); d != 33*time.Millisecond {
		t.Errorf("tras el atasco delay = %s, quería 33ms: estaría soltando una ráfaga", d)
	}
}

func TestPacerJitterDeAudio(t *testing.T) {
	r := &reloj{t: time.Unix(1000, 0)}
	p := newPacer(r.now)
	p.delay(1000)
	if d := p.delay(980); d != 0 {
		t.Errorf("un audio 20 ms anterior a la base sale ya, no en %s", d)
	}
}
