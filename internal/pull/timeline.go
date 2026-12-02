package pull

// timeline cose en una sola línea de tiempo los timestamps de varias fuentes.
//
// Es lo que hace que cambiar de fuente no corte la emisión. Cada proceso de ffmpeg
// arranca sus timestamps cerca de 0, y los sinks descartan todo lo que llegue con un
// timestamp anterior a su base (relay.timebase, spec §3.2): sin esta costura, la fuente
// de respaldo quedaría congelada hasta alcanzar el tiempo de la principal. Con ella, el
// motor ve un solo publisher cuyo tiempo nunca retrocede, y los sinks mantienen su
// conexión con la plataforma durante el cambio.
type timeline struct {
	started bool
	segNew  bool
	offset  uint32 // tiempo de salida en el que arranca el segmento actual
	base    uint32 // primer timestamp de entrada del segmento actual
	prevIn  uint32
	last    uint32 // mayor timestamp de salida emitido
}

// gapMS es el hueco que se deja entre el último frame de una fuente y el primero de la
// siguiente: un frame a 30 fps. Cero haría coincidir dos frames en el mismo instante.
const gapMS = 33

// backJumpMS es cuánto puede retroceder la entrada antes de tratarlo como un salto (una
// discontinuidad del HLS, un reinicio del codificador remoto) en vez de jitter normal
// entre audio y video, que se mueve en decenas de milisegundos.
const backJumpMS = 1000

// newSegment avisa de que los próximos timestamps vienen de una fuente nueva.
func (t *timeline) newSegment() { t.segNew = true }

// mapTS traduce un timestamp de entrada al de salida.
func (t *timeline) mapTS(in uint32) uint32 {
	if !t.segNew && t.started && in+backJumpMS < t.prevIn {
		t.segNew = true
	}
	if t.segNew || !t.started {
		t.base = in
		if t.started {
			t.offset = t.last + gapMS
		}
		t.segNew = false
		t.started = true
	}
	t.prevIn = in
	out := t.offset
	if in > t.base {
		out += in - t.base
	}
	if out > t.last {
		t.last = out
	}
	return out
}
