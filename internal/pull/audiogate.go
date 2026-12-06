package pull

import "time"

// ventanaNivelInicial es la duración que cuenta el primer nivel de un tramo cuando aún no
// se conoce la separación entre niveles (las mediciones son de 100 ms).
const ventanaNivelInicial = 100 * time.Millisecond

// audioGate decide cuándo "empieza" el audio del directo: cuando el nivel se mantiene por
// encima del umbral durante min de forma continua. Un pico aislado no cuenta: cualquier
// nivel igual o por debajo del umbral reinicia el tramo.
type audioGate struct {
	umbralDB float64
	min      time.Duration

	enTramo bool
	inicio  time.Duration // PTS del primer nivel del tramo
	ultimo  time.Duration // PTS del último nivel del tramo
	ventana time.Duration // separación observada entre niveles
	hecho   bool
}

func newAudioGate(thresholdDB float64, min time.Duration) *audioGate {
	return &audioGate{umbralDB: thresholdDB, min: min}
}

// feed recibe el siguiente nivel. Devuelve ok una sola vez, con onset = PTS del inicio del
// tramo continuo por encima del umbral que alcanzó min.
func (g *audioGate) feed(l AudioLevel) (onset time.Duration, ok bool) {
	if g.hecho {
		return 0, false
	}
	if !(l.RMSdB > g.umbralDB) {
		g.enTramo = false
		return 0, false
	}
	if !g.enTramo {
		g.enTramo = true
		g.inicio = l.PTS
		g.ventana = ventanaNivelInicial
	} else if d := l.PTS - g.ultimo; d > 0 {
		g.ventana = d
	}
	g.ultimo = l.PTS
	if l.PTS-g.inicio+g.ventana >= g.min {
		g.hecho = true
		return g.inicio, true
	}
	return 0, false
}
