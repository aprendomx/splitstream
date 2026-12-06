package pull

import (
	"math"
	"testing"
	"time"
)

const ventana = 100 * time.Millisecond

// alimenta n niveles de db empezando en pts y devuelve el último pts usado, el onset y si
// hubo ok en alguno.
func alimentar(g *audioGate, pts time.Duration, n int, db float64) (sig time.Duration, onset time.Duration, ok bool) {
	for i := 0; i < n; i++ {
		if o, k := g.feed(AudioLevel{PTS: pts, RMSdB: db}); k {
			onset, ok = o, true
		}
		pts += ventana
	}
	return pts, onset, ok
}

func TestAudioGateIgnoraPicos(t *testing.T) {
	g := newAudioGate(-50, 2*time.Second)
	pts := time.Duration(0)
	var ok bool
	pts, _, ok = alimentar(g, pts, 20, math.Inf(-1))
	if ok {
		t.Fatal("el silencio no debe disparar")
	}
	pts, _, ok = alimentar(g, pts, 1, -20)
	if ok {
		t.Fatal("un pico no debe disparar")
	}
	pts, _, ok = alimentar(g, pts, 10, math.Inf(-1))
	if ok {
		t.Fatal("el silencio tras el pico no debe disparar")
	}
	inicio := pts
	_, onset, ok := alimentar(g, pts, 21, -30)
	if !ok {
		t.Fatal("el tramo sostenido de 2,1 s debía disparar")
	}
	if onset != inicio {
		t.Fatalf("onset = %v, quiero %v (inicio del tramo sostenido)", onset, inicio)
	}
}

func TestAudioGateSuenaDesdeElPrincipio(t *testing.T) {
	g := newAudioGate(-50, 2*time.Second)
	first := 3 * time.Second
	sig, onset, ok := alimentar(g, first, 21, -20)
	if !ok || onset != first {
		t.Fatalf("onset = %v ok=%v, quiero %v true", onset, ok, first)
	}
	if _, _, ok := alimentar(g, sig, 5, -20); ok {
		t.Fatal("ok solo debe darse una vez")
	}
}

func TestAudioGateUmbral(t *testing.T) {
	g := newAudioGate(-50, 2*time.Second)
	if _, _, ok := alimentar(g, 0, 100, -50.5); ok {
		t.Fatal("un nivel por debajo del umbral no debe disparar")
	}
	// Exactamente en el umbral tampoco cuenta como por encima.
	if _, _, ok := alimentar(g, 20*time.Second, 100, -50); ok {
		t.Fatal("un nivel igual al umbral no debe disparar")
	}
}
