package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/aprendomx/splitstream/internal/pull"
	"github.com/aprendomx/splitstream/internal/store"
)

// URLSourceController gobierna la fuente por URL. Lo cumple *pull.Supervisor; es una
// interfaz para que los tests de la API no necesiten ffmpeg.
type URLSourceController interface {
	Start(ctx context.Context, cfg pull.Config) error
	Stop()
	Status() pull.Status
}

// URLSourceTools dice qué herramientas externas encuentra el servidor. Es una función, y
// no un valor fijo del arranque, para que instalar yt-dlp con el servidor encendido se
// note sin reiniciarlo.
type URLSourceTools func() (ffmpeg, ytdlp bool)

// urlSourceItemDTO es una fuente de la lista.
type urlSourceItemDTO struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// urlSourceSettingsDTO es la configuración guardada; también el cuerpo de PUT.
type urlSourceSettingsDTO struct {
	StallSeconds    int  `json:"stall_seconds"`
	EndGraceSeconds int  `json:"end_grace_seconds"`
	WaitMinutes     int  `json:"wait_minutes"`
	PollSeconds     int  `json:"poll_seconds"`
	ReturnToPrimary bool `json:"return_to_primary"`
	MaxHeight       int  `json:"max_height"`
	// Transcode recodifica el video (fotogramas clave fijos, bitrate constante) en vez de
	// copiarlo tal cual. VideoKbps 0 = automático según max_height.
	Transcode       bool `json:"transcode"`
	VideoKbps       int  `json:"video_kbps"`
	KeyframeSeconds int  `json:"keyframe_seconds"`
	// Reels de espera: se emite un reel mientras el directo no trae audio. El umbral
	// (dB), el audio sostenido que da por iniciado el directo (ms) y el tope de espera
	// (minutos, 0 = sin límite).
	ReelsEnabled        bool               `json:"reels_enabled"`
	AudioThresholdDB    int                `json:"audio_threshold_db"`
	AudioMinMS          int                `json:"audio_min_ms"`
	AudioMaxWaitMinutes int                `json:"audio_max_wait_minutes"`
	Sources             []urlSourceItemDTO `json:"sources"`
}

// urlSourcePutRequest es el cuerpo de PUT /api/url-source. Los ajustes de reels son
// punteros: un cliente anterior que no los manda conserva lo guardado.
type urlSourcePutRequest struct {
	StallSeconds        int                `json:"stall_seconds"`
	EndGraceSeconds     int                `json:"end_grace_seconds"`
	WaitMinutes         int                `json:"wait_minutes"`
	PollSeconds         int                `json:"poll_seconds"`
	ReturnToPrimary     bool               `json:"return_to_primary"`
	MaxHeight           int                `json:"max_height"`
	Transcode           bool               `json:"transcode"`
	VideoKbps           int                `json:"video_kbps"`
	KeyframeSeconds     int                `json:"keyframe_seconds"`
	ReelsEnabled        *bool              `json:"reels_enabled"`
	AudioThresholdDB    *int               `json:"audio_threshold_db"`
	AudioMinMS          *int               `json:"audio_min_ms"`
	AudioMaxWaitMinutes *int               `json:"audio_max_wait_minutes"`
	Sources             []urlSourceItemDTO `json:"sources"`
}

// urlSourceStateDTO es lo que se sabe de una fuente durante una sesión.
type urlSourceStateDTO struct {
	Name      string     `json:"name"`
	URL       string     `json:"url"`
	Status    string     `json:"status"`
	VideoID   string     `json:"video_id"`
	Title     string     `json:"title"`
	Pinned    bool       `json:"pinned"`
	OnAir     bool       `json:"on_air"`
	LastError string     `json:"last_error"`
	CheckedAt *time.Time `json:"checked_at"`
}

// urlSourceRunDTO es el estado del supervisor.
type urlSourceRunDTO struct {
	// State es idle, waiting, live, switching o stopping.
	State     string              `json:"state"`
	Current   int                 `json:"current"`
	StartedAt *time.Time          `json:"started_at"`
	WaitUntil *time.Time          `json:"wait_until"`
	Switches  int                 `json:"switches"`
	Sources   []urlSourceStateDTO `json:"sources"`
	// Reel es el reel que suena, si hay. AwaitingAudio: hay un directo abierto y su audio
	// aún no ha empezado.
	Reel          string `json:"reel"`
	AwaitingAudio bool   `json:"awaiting_audio"`
	// AudioPending: el motor retiene los destinos «al iniciar el audio» (dura toda la
	// espera: reels, cambio de fuente antes del audio, carpeta de reels vacía).
	AudioPending bool `json:"audio_pending"`
	// BlockedUntil: YouTube no atiende a esta conexión (pide descartar un bot); no se le
	// vuelve a preguntar hasta entonces. null si no hay bloqueo.
	BlockedUntil *time.Time `json:"blocked_until"`
}

// urlSourceToolsDTO dice si el servidor tiene lo que la fuente por URL necesita.
type urlSourceToolsDTO struct {
	FFmpeg bool `json:"ffmpeg"`
	YtDlp  bool `json:"yt_dlp"`
	// Encoder es el codificador H.264 que usa la recodificación (p. ej. h264_videotoolbox).
	Encoder string `json:"encoder"`
	// AutoVideoKbps es el bitrate que usaría la recodificación en automático con la
	// resolución máxima guardada.
	AutoVideoKbps int `json:"auto_video_kbps"`
	// ReelsDir es la carpeta donde dejar los reels; ReelsCount, cuántos hay.
	ReelsDir   string `json:"reels_dir"`
	ReelsCount int    `json:"reels_count"`
	// YouTubeCookies: yt-dlp consulta YouTube con cookies (del panel o de la variable).
	YouTubeCookies bool `json:"youtube_cookies"`
	// YouTubeCookiesRejected: YouTube rechazó esas cookies y se consulta sin ellas.
	YouTubeCookiesRejected bool `json:"youtube_cookies_rejected"`
}

// urlSourceDTO es la respuesta de GET y PUT /api/url-source.
type urlSourceDTO struct {
	Settings urlSourceSettingsDTO `json:"settings"`
	Run      urlSourceRunDTO      `json:"run"`
	Tools    urlSourceToolsDTO    `json:"tools"`
}

// urlSourceStartRequest es el cuerpo, opcional, de POST /api/url-source/start. Sirve para
// que un cron o un atajo arranque con otra espera sin tocar lo guardado.
type urlSourceStartRequest struct {
	WaitMinutes *int `json:"wait_minutes"`
}

func settingsToDTO(s *store.URLSourceSettings) urlSourceSettingsDTO {
	out := urlSourceSettingsDTO{
		StallSeconds: s.StallSeconds, EndGraceSeconds: s.EndGraceSeconds, WaitMinutes: s.WaitMinutes,
		PollSeconds: s.PollSeconds, ReturnToPrimary: s.ReturnToPrimary, MaxHeight: s.MaxHeight,
		Transcode: s.Transcode, VideoKbps: s.VideoKbps, KeyframeSeconds: s.KeyframeSeconds,
		ReelsEnabled: s.ReelsEnabled, AudioThresholdDB: s.AudioThresholdDB, AudioMinMS: s.AudioMinMS,
		AudioMaxWaitMinutes: s.AudioMaxWaitMinutes,
		Sources:             make([]urlSourceItemDTO, len(s.Sources)),
	}
	for i, src := range s.Sources {
		out.Sources[i] = urlSourceItemDTO{Name: src.Name, URL: src.URL}
	}
	return out
}

func (s *Server) urlSourceRun() urlSourceRunDTO {
	out := urlSourceRunDTO{State: string(pull.StateIdle), Current: -1, Sources: []urlSourceStateDTO{}}
	if s.urlSource == nil {
		return out
	}
	st := s.urlSource.Status()
	out.State, out.Current, out.StartedAt, out.WaitUntil, out.Switches =
		string(st.State), st.Current, st.StartedAt, st.WaitUntil, st.Switches
	out.Reel, out.AwaitingAudio, out.BlockedUntil = st.Reel, st.AwaitingAudio, st.BlockedUntil
	if s.engine != nil {
		out.AudioPending = s.engine.Session().AudioPending
	}
	for _, src := range st.Sources {
		out.Sources = append(out.Sources, urlSourceStateDTO{
			Name: src.Name, URL: src.URL, Status: string(src.Status), VideoID: src.VideoID,
			Title: src.Title, Pinned: src.Pinned, OnAir: src.OnAir, LastError: src.LastError,
			CheckedAt: src.CheckedAt,
		})
	}
	return out
}

func (s *Server) urlSourceTools(ctx context.Context, st *store.URLSourceSettings) urlSourceToolsDTO {
	out := urlSourceToolsDTO{
		Encoder: s.urlEncoder, AutoVideoKbps: store.AutoVideoKbps(st.MaxHeight), ReelsDir: s.reelsDir,
	}
	if s.reelsDir != "" {
		if reels, err := pull.ListReels(s.reelsDir); err == nil {
			out.ReelsCount = len(reels)
		}
	}
	if s.urlTools != nil {
		out.FFmpeg, out.YtDlp = s.urlTools()
	}
	ck := s.cookiesYouTube(ctx)
	out.YouTubeCookies = ck.Source != cookiesNinguna
	out.YouTubeCookiesRejected = ck.Rejected
	return out
}

func (s *Server) writeURLSource(w http.ResponseWriter, r *http.Request, st *store.URLSourceSettings) {
	writeJSON(w, http.StatusOK, urlSourceDTO{
		Settings: settingsToDTO(st), Run: s.urlSourceRun(), Tools: s.urlSourceTools(r.Context(), st),
	})
}

func (s *Server) handleGetURLSource(w http.ResponseWriter, r *http.Request) {
	st, err := s.db.URLSourceSettings(r.Context())
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.writeURLSource(w, r, st)
}

// handlePutURLSource reemplaza la configuración. Con una sesión en marcha se guarda igual:
// lo nuevo vale para la siguiente. Cambiar la lista a mitad de emisión, con fuentes ya
// fijadas a su video, abriría más preguntas de las que resuelve.
func (s *Server) handlePutURLSource(w http.ResponseWriter, r *http.Request) {
	var in urlSourcePutRequest
	if !decodeBody(w, r, &in) {
		return
	}
	if in.KeyframeSeconds == 0 {
		// Los clientes de antes de la 1.2.2 no mandan el campo: que no les falle el PUT.
		in.KeyframeSeconds = 2
	}
	cfg := store.URLSourceSettings{
		StallSeconds: in.StallSeconds, EndGraceSeconds: in.EndGraceSeconds, WaitMinutes: in.WaitMinutes,
		PollSeconds: in.PollSeconds, ReturnToPrimary: in.ReturnToPrimary, MaxHeight: in.MaxHeight,
		Transcode: in.Transcode, VideoKbps: in.VideoKbps, KeyframeSeconds: in.KeyframeSeconds,
	}
	// Lo que el cuerpo no trae de los reels se conserva de lo guardado.
	actual, err := s.db.URLSourceSettings(r.Context())
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	cfg.ReelsEnabled, cfg.AudioThresholdDB = actual.ReelsEnabled, actual.AudioThresholdDB
	cfg.AudioMinMS, cfg.AudioMaxWaitMinutes = actual.AudioMinMS, actual.AudioMaxWaitMinutes
	if in.ReelsEnabled != nil {
		cfg.ReelsEnabled = *in.ReelsEnabled
	}
	if in.AudioThresholdDB != nil {
		cfg.AudioThresholdDB = *in.AudioThresholdDB
	}
	if in.AudioMinMS != nil {
		cfg.AudioMinMS = *in.AudioMinMS
	}
	if in.AudioMaxWaitMinutes != nil {
		cfg.AudioMaxWaitMinutes = *in.AudioMaxWaitMinutes
	}
	for i, src := range in.Sources {
		if err := pull.ValidateURL(src.URL); err != nil {
			writeError(w, http.StatusBadRequest, codeInvalidInput, mensajeFuenteInvalida(i+1))
			return
		}
		cfg.Sources = append(cfg.Sources, store.URLSource{Name: src.Name, URL: src.URL})
	}
	st, err := s.db.SaveURLSourceSettings(r.Context(), cfg)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.writeURLSource(w, r, st)
}

// mensajeFuenteInvalida está aparte para que el test de traducciones reconozca la
// plantilla.
func mensajeFuenteInvalida(n int) string {
	return fmt.Sprintf("la fuente %d no tiene una URL válida: usa https://, rtmp:// o srt://", n)
}

// handleStartURLSource arma la fuente por URL con lo guardado. Vuelve enseguida: la
// espera a que alguna fuente esté en vivo y la emisión ocurren en segundo plano, y GET
// /api/url-source dice cómo van.
func (s *Server) handleStartURLSource(w http.ResponseWriter, r *http.Request) {
	if s.urlSource == nil {
		writeError(w, http.StatusConflict, codeConflict, "la fuente por URL no está disponible en este servidor")
		return
	}
	var in urlSourceStartRequest
	if r.Body != nil {
		// El cuerpo es opcional: un POST vacío arranca con lo guardado.
		if err := decodeOptional(w, r, &in); err != nil {
			writeError(w, http.StatusBadRequest, codeInvalidInput, "cuerpo JSON inválido")
			return
		}
	}
	if in.WaitMinutes != nil && (*in.WaitMinutes < 0 || *in.WaitMinutes > 1440) {
		writeError(w, http.StatusBadRequest, codeInvalidInput, "la espera al iniciar debe estar entre 0 y 1440 minutos")
		return
	}
	ctx := r.Context()
	st, err := s.db.URLSourceSettings(ctx)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if st.ReelsEnabled && in.WaitMinutes != nil && *in.WaitMinutes < 1 {
		writeError(w, http.StatusBadRequest, codeInvalidInput, "los reels de espera necesitan una espera al iniciar mayor que 0")
		return
	}
	if len(st.Sources) == 0 {
		writeError(w, http.StatusBadRequest, codeInvalidInput, "no hay fuentes configuradas: añade al menos una URL")
		return
	}
	ffmpeg, ytdlp := false, false
	if s.urlTools != nil {
		ffmpeg, ytdlp = s.urlTools()
	}
	if !ffmpeg {
		writeError(w, http.StatusConflict, codeConflict, "falta ffmpeg en el servidor: instálalo para usar la fuente por URL")
		return
	}
	if !ytdlp && necesitaYtDlp(st.Sources) {
		writeError(w, http.StatusConflict, codeConflict, "falta yt-dlp en el servidor: hace falta para las fuentes de YouTube")
		return
	}
	if s.engine != nil && s.engine.Session().ID != 0 {
		writeError(w, http.StatusConflict, codeConflict, "ya hay una emisión en curso")
		return
	}

	cfg := pull.Config{
		StallTimeout:    time.Duration(st.StallSeconds) * time.Second,
		EndGrace:        time.Duration(st.EndGraceSeconds) * time.Second,
		WaitLive:        time.Duration(st.WaitMinutes) * time.Minute,
		PollInterval:    time.Duration(st.PollSeconds) * time.Second,
		ReturnToPrimary: st.ReturnToPrimary,
		MaxHeight:       st.MaxHeight,
	}
	// Con reels el reel y el directo comparten conexión: la salida es de formato fijo
	// aunque la recodificación esté apagada.
	if st.Transcode || st.ReelsEnabled {
		kbps := st.VideoKbps
		if kbps == 0 {
			kbps = store.AutoVideoKbps(st.MaxHeight)
		}
		cfg.Encode = &pull.Encode{
			Kbps: kbps, KeyframeSeconds: st.KeyframeSeconds, MaxHeight: st.MaxHeight, Fixed: st.ReelsEnabled,
		}
	}
	if st.ReelsEnabled {
		cfg.Reels = &pull.ReelsConfig{Dir: s.reelsDir}
	}
	alAudio, err := s.hayDestinoAlAudio(ctx)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if st.ReelsEnabled || alAudio {
		cfg.Audio = &pull.AudioWait{
			ThresholdDB:   float64(st.AudioThresholdDB),
			Min:           time.Duration(st.AudioMinMS) * time.Millisecond,
			MaxWait:       time.Duration(st.AudioMaxWaitMinutes) * time.Minute,
			RecordAtAudio: st.ReelsEnabled,
		}
	}
	if in.WaitMinutes != nil {
		cfg.WaitLive = time.Duration(*in.WaitMinutes) * time.Minute
	}
	for _, src := range st.Sources {
		cfg.Sources = append(cfg.Sources, pull.Source{Name: src.Name, URL: src.URL})
	}
	// El contexto es el de vida del proceso, NO el de la petición: la sesión dura horas y
	// la petición, milisegundos.
	if err := s.urlSource.Start(s.baseCtx, cfg); err != nil {
		if errors.Is(err, pull.ErrRunning) {
			writeError(w, http.StatusConflict, codeConflict, "la fuente por URL ya está en marcha")
			return
		}
		s.logger.Error("no se pudo arrancar la fuente por URL", "err", err)
		writeError(w, http.StatusInternalServerError, codeInternal, "no se pudo arrancar la fuente por URL")
		return
	}
	s.writeURLSource(w, r, st)
}

// handleStopURLSource detiene la fuente por URL y cierra su sesión. Sin sesión no hace
// nada: detener dos veces no es un error.
func (s *Server) handleStopURLSource(w http.ResponseWriter, r *http.Request) {
	if s.urlSource != nil {
		s.urlSource.Stop()
	}
	st, err := s.db.URLSourceSettings(r.Context())
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.writeURLSource(w, r, st)
}

// hayDestinoAlAudio dice si algún destino habilitado conecta cuando llega el audio.
func (s *Server) hayDestinoAlAudio(ctx context.Context) (bool, error) {
	dests, err := s.db.ListDestinations(ctx)
	if err != nil {
		return false, err
	}
	for _, d := range dests {
		if d.Enabled && d.ConnectOn == store.ConnectOnAudio {
			return true, nil
		}
	}
	return false, nil
}

// necesitaYtDlp dice si alguna fuente no es un flujo directo.
func necesitaYtDlp(srcs []store.URLSource) bool {
	for _, src := range srcs {
		if pull.NeedsResolver(src.URL) {
			return true
		}
	}
	return false
}

// decodeOptional decodifica un cuerpo JSON que puede venir vacío.
func decodeOptional(w http.ResponseWriter, r *http.Request, dst any) error {
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(dst)
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}
