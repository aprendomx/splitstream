package pull

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrBlocked es la respuesta de YouTube cuando deja de atender a esta conexión: pide
// iniciar sesión para descartar un bot, o contesta 429. No dice nada de la fuente, sino
// de la IP, así que afecta a todas las de YouTube a la vez.
var ErrBlocked = errors.New("YouTube no atiende las consultas de esta conexión")

// Espera entre consultas a YouTube mientras dura el bloqueo: empieza en bloqueoInicial y
// se duplica hasta bloqueoMax. Insistir al ritmo normal puede alargarlo. Variables por
// los tests.
var (
	bloqueoInicial = 2 * time.Minute
	bloqueoMax     = 15 * time.Minute
)

// esBloqueo reconoce el bloqueo en lo que escribe yt-dlp.
func esBloqueo(stderr string) bool {
	m := strings.ToLower(stderr)
	return strings.Contains(m, "not a bot") ||
		strings.Contains(m, "http error 429") ||
		strings.Contains(m, "too many requests")
}

// bloqueo lleva la cuenta del bloqueo de YouTube en una sesión. Lo protege Supervisor.mu.
type bloqueo struct {
	desde  time.Time     // última respuesta de bloqueo
	espera time.Duration // cuánto se deja de consultar desde entonces; 0 = sin bloqueo
}

func (b *bloqueo) activo() bool { return b.espera > 0 }

// hasta es cuándo se puede volver a consultar. tope acota la espera (0 = sin tope).
func (b *bloqueo) hasta(tope time.Duration) time.Time {
	e := b.espera
	if tope > 0 && e > tope {
		e = tope
	}
	return b.desde.Add(e)
}

// anotar registra un bloqueo y dice si es nuevo. inicio es cuándo empezó la consulta: las
// que ya estaban en vuelo al bloquearse cuentan como el mismo aviso y no alargan la espera.
func (b *bloqueo) anotar(inicio, ahora time.Time) bool {
	switch {
	case !b.activo():
		b.desde, b.espera = ahora, bloqueoInicial
		return true
	case inicio.After(b.desde):
		b.desde, b.espera = ahora, minDur(b.espera*2, bloqueoMax)
	}
	return false
}

// levantar quita el bloqueo si la consulta que salió bien empezó después de él, y dice si
// lo había.
func (b *bloqueo) levantar(inicio time.Time) bool {
	if !b.activo() || !inicio.After(b.desde) {
		return false
	}
	*b = bloqueo{}
	return true
}

// topeBloqueo acota la espera cuando la sesión está al aire sin ninguna fuente: ahí
// EndGrace la termina, y hay que llegar a preguntar varias veces antes. Con s.mu tomado.
func (s *Supervisor) topeBloqueo() time.Duration {
	if s.state == StateSwitching {
		return s.cfg.EndGrace / 3
	}
	return 0
}

// saltarPorBloqueo dice si la fuente i no se debe consultar todavía. La deja sin dirección
// de video: con la de antes del bloqueo se reabriría en bucle un directo ya terminado.
func (s *Supervisor) saltarPorBloqueo(i int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.bloqueo.activo() || !s.deps.now().Before(s.bloqueo.hasta(s.topeBloqueo())) {
		return false
	}
	if st := &s.sources[i]; st.Status != StatusEnded {
		st.Status = StatusError
		st.LastError = ErrBlocked.Error()
	}
	s.resolved[i].MediaURL = ""
	return true
}

// anotarBloqueo actualiza el bloqueo con el resultado de una consulta a YouTube y avisa
// cuando empieza y cuando se levanta.
func (s *Supervisor) anotarBloqueo(inicio time.Time, err error) {
	s.mu.Lock()
	var empieza, termina bool
	switch {
	case errors.Is(err, ErrBlocked):
		empieza = s.bloqueo.anotar(inicio, s.deps.now())
	case err == nil:
		termina = s.bloqueo.levantar(inicio)
	}
	s.mu.Unlock()
	if empieza {
		s.deps.Events("warn", "url_source_blocked", fmt.Sprintf("%v: las consultas se espacian hasta que vuelva a responder", err))
	}
	if termina {
		s.deps.Events("info", "url_source_unblocked", "YouTube vuelve a responder: se consulta al ritmo normal")
	}
}

// ReintentarYouTube quita la espera del bloqueo: la próxima ronda consulta YouTube sin
// esperar. Es para cuando cambian las cookies, que pueden ser justo lo que lo levanta. Si
// YouTube sigue bloqueando, la espera vuelve a empezar en bloqueoInicial.
func (s *Supervisor) ReintentarYouTube() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bloqueo = bloqueo{}
	s.avisoCookies = false
}

// avisarCookiesRechazadas registra, una vez por sesión, que YouTube rechazó las cookies y
// que se consulta sin ellas.
func (s *Supervisor) avisarCookiesRechazadas(rechazadas bool) {
	if !rechazadas {
		return
	}
	s.mu.Lock()
	ya := s.avisoCookies
	s.avisoCookies = true
	s.mu.Unlock()
	if !ya {
		s.deps.Events("warn", "youtube_cookies_rejected",
			"YouTube rechazó las cookies (pide comprobar que no eres un bot) y sin ellas sí responde: "+
				"se consulta sin cookies. Expórtalas otra vez o bórralas")
	}
}
