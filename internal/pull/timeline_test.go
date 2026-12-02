package pull

import "testing"

func TestTimelineNuncaRetrocedeAlCambiarDeFuente(t *testing.T) {
	var tl timeline
	tl.newSegment()
	for _, in := range []uint32{0, 33, 66, 5000} {
		tl.mapTS(in)
	}
	if tl.last != 5000 {
		t.Fatalf("last = %d, quería 5000", tl.last)
	}

	// La fuente de respaldo arranca otra vez cerca de 0.
	tl.newSegment()
	if got := tl.mapTS(0); got != 5000+gapMS {
		t.Errorf("primer ts del respaldo = %d, quería %d", got, 5000+gapMS)
	}
	if got := tl.mapTS(100); got != 5100+gapMS {
		t.Errorf("ts = %d, quería %d", got, 5100+gapMS)
	}
}

func TestTimelinePrimerSegmentoEmpiezaEnCero(t *testing.T) {
	var tl timeline
	tl.newSegment()
	// Un HLS en vivo no siempre empieza en 0.
	if got := tl.mapTS(90_000); got != 0 {
		t.Errorf("ts = %d, quería 0", got)
	}
	if got := tl.mapTS(90_033); got != 33 {
		t.Errorf("ts = %d, quería 33", got)
	}
}

func TestTimelineJitterNoEsSalto(t *testing.T) {
	var tl timeline
	tl.newSegment()
	tl.mapTS(1000)
	tl.mapTS(2000)
	// Audio 40 ms por detrás del último video: jitter normal, no una fuente nueva.
	if got := tl.mapTS(1960); got != 960 {
		t.Errorf("ts = %d, quería 960", got)
	}
	// Anterior a la base del segmento: se ancla en el inicio en vez de dar la vuelta.
	if got := tl.mapTS(990); got != 0 {
		t.Errorf("ts = %d, quería 0", got)
	}
}

func TestTimelineSaltoAtrasEnLaMismaFuenteSeCose(t *testing.T) {
	var tl timeline
	tl.newSegment()
	tl.mapTS(0)
	tl.mapTS(60_000)
	// El HLS remoto se reinicia: la entrada vuelve a 0 sin que cambie la fuente.
	if got := tl.mapTS(0); got != 60_000+gapMS {
		t.Errorf("ts tras el reinicio = %d, quería %d", got, 60_000+gapMS)
	}
}
