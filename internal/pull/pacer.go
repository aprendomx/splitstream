package pull

import "time"

// pacer reparte los mensajes a ritmo real.
//
// ffmpeg lee un HLS en vivo a ráfagas: cada segmento nuevo —de 2 a 5 segundos de media—
// llega entero en una fracción de segundo, y al arrancar o al cambiar de fuente llega de
// golpe la ventana de varios segmentos que publica el manifiesto. OBS nunca hace eso:
// manda la señal según se produce. La cola de cada destino está pensada para OBS y tira
// vídeo en cuanto acumula más de 3 s de media pendiente (relay.DefaultMaxSpanMillis), así
// que sin este reparto cada segmento la desbordaba aunque la subida aguantara: el panel
// decía «descartando vídeo» con la red sobrada. Se vio en la primera mañanera real.
//
// El reparto hace que lo que entra al motor tenga el ritmo de una emisión en vivo: cada
// mensaje sale cuando le toca según su timestamp, no cuando ffmpeg lo suelta. El precio es
// ir unos segundos por detrás del directo original, que para retransmitir no importa.
type pacer struct {
	now     func() time.Time
	started bool
	base    time.Time // instante en que salió baseTS
	baseTS  uint32
}

const (
	// maxLate es cuánto puede ir atrasado un mensaje antes de dar el retraso por bueno.
	// Si ffmpeg se atasca unos segundos (red, un segmento lento, el cambio de fuente),
	// recuperar el tiempo perdido sería soltar otra ráfaga, justo lo que se quiere evitar:
	// se acepta el retraso y se sigue a ritmo real desde ahí. Medio segundo de ráfaga cabe
	// de sobra en la cola de 3 s.
	maxLate = 500 * time.Millisecond
	// maxAhead acota cuánto se puede esperar por un mensaje. Un salto hacia delante en los
	// timestamps (una discontinuidad del HLS) no debe congelar la salida ese tiempo.
	maxAhead = 2 * time.Second
)

func newPacer(now func() time.Time) *pacer { return &pacer{now: now} }

// delay dice cuánto esperar antes de reenviar el mensaje con timestamp ts (ya cosido por
// timeline, así que nunca retrocede más que el jitter entre audio y vídeo).
func (p *pacer) delay(ts uint32) time.Duration {
	now := p.now()
	if !p.started {
		p.started, p.base, p.baseTS = true, now, ts
		return 0
	}
	if ts < p.baseTS {
		return 0 // jitter de audio contra vídeo: sale ya
	}
	d := p.base.Add(time.Duration(ts-p.baseTS) * time.Millisecond).Sub(now)
	if d < -maxLate || d > maxAhead {
		p.base, p.baseTS = now, ts
		return 0
	}
	if d < 0 {
		return 0
	}
	return d
}
