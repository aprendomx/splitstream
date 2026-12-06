# Reels de espera y destinos que esperan el audio — plan de implementación

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** La fuente por URL emite reels en bucle desde Iniciar hasta que el directo tiene audio, cambia al directo sin perder las primeras palabras y conecta en ese momento los destinos marcados «al iniciar el audio».

**Architecture:** Dos ffmpeg (reels y directo) y el cambio en Go (enfoque 1 del diseño). El supervisor de `internal/pull` reproduce los reels por el mismo camino de salida (timeline + pacer + `Engine.OnMessage`), abre el directo con medición de nivel RMS en una segunda salida de ffmpeg, guarda el directo en un búfer desde keyframes y, al detectar el audio, emite desde el keyframe anterior al primer sonido y llama a `Engine.ReleaseAudio()`, que construye los sinks diferidos.

**Tech Stack:** Go 1.26, ffmpeg (libx264, astats/ametadata), SQLite (migraciones embebidas), Vue 3 + Quasar.

**Spec:** `docs/superpowers/specs/2026-12-05-reels-y-espera-de-audio-design.md` — léelo entero antes de empezar.

## Global Constraints

- Go 1.26, sin dependencias Go nuevas; ffmpeg sigue siendo externo.
- Sin reels activados, la recodificación sigue exactamente como hoy: `TestURLSourceTranscodeEndToEnd` (`test/integration/urlsource_test.go`) y `TestArgsCopiaYRecodificacion` no cambian.
- Formato fijo (solo con reels): H.264 libx264 con `pull.Encode`, tamaño 16:9 de `MaxHeight`, **30 fps**, AAC 48 kHz estéreo **160 kbps**, perfil/nivel/etiquetas de color fijados.
- Defaults: umbral RMS **−50 dB** (rango −90 a −10), duración mínima **2 s** (0,5–10), tiempo máximo sin audio **5 min** (0–60, 0 = sin límite), ventana de medición ~100 ms.
- Extensiones de reels: `.mp4 .mov .m4v .mkv .webm` (sin distinguir mayúsculas), sin subcarpetas, orden por nombre, relistado en cada vuelta.
- `SPLITSTREAM_REELS_DIR`, por defecto `filepath.Join(filepath.Dir(DBPath), "reels")`; se crea al arrancar.
- Con reels activados, `WaitMinutes ≥ 1`.
- Nombres y textos en español, como el resto del código; textos del panel en `web/src/i18n/es.json` y `en.json`.
- Tests sin YouTube: fuentes generadas con ffmpeg `lavfi`; los que necesitan ffmpeg hacen `t.Skip` si no está.
- Commits: el hook bloquea comandos largos que contengan `git commit` junto a opciones tipo `-n…`: escribir el mensaje en un archivo y hacer `git commit -F archivo` en un comando aparte.

## Review Focus

1. **Backlog del preroll y el detector de congelamiento:** tras el cambio, la salida va unos segundos por detrás de lo que llega; ni la cola entre el demuxer y el bucle ni el detector de congelamiento deben dispararse por ello (test en Task 7).
2. **Reel corrupto o carpeta que se vacía durante la sesión:** se salta el reel / si una vuelta entera no da video se dejan los reels y la sesión sigue esperando el directo (tests en Task 6).
3. **Directo que ya suena desde el primer instante** (sin intro): el cambio es inmediato, sin esperar la duración mínima entera más allá de lo necesario, y empieza en el primer keyframe (test en Task 4).
4. **Destino editado o activado durante la espera del audio:** un destino «al iniciar el audio» no se conecta antes de tiempo por `applyHot`, ni la grabación con reels por el PATCH de grabación (tests en Task 8).
5. **Detener la fuente durante los reels:** Stop termina reels, directo y sesión sin goroutines colgadas (test en Task 7, con `-race`).

---

### Task 1: Base de datos — ajustes de reels y momento de conexión del destino

**Files:**
- Create: `internal/store/migrations/0012_reels_audio.sql`
- Modify: `internal/store/url_source.go`, `internal/store/destinations.go`, constante `SchemaVersion` (donde esté definida, hoy `11`)
- Test: `internal/store/url_source_test.go`, `internal/store/destinations_test.go`

**Interfaces:**
- Produces:
  - `URLSourceSettings` gana `ReelsEnabled bool`, `AudioThresholdDB int`, `AudioMinMS int`, `AudioMaxWaitMinutes int`.
  - `type ConnectOn string`; `const ConnectOnStart ConnectOn = "start"`, `ConnectOnAudio ConnectOn = "audio"`.
  - `Destination.ConnectOn ConnectOn` (siempre relleno; `start` si no hay fila), `NewDestination.ConnectOn ConnectOn` (vacío = start), `DestinationPatch.ConnectOn *ConnectOn`.

- [ ] **Step 1: Write the failing tests**
  - `TestURLSourceReelsPorDefecto`: tras migrar, `ReelsEnabled=false`, `AudioThresholdDB=-50`, `AudioMinMS=2000`, `AudioMaxWaitMinutes=5`.
  - `TestURLSourceReelsValidacion`: rechaza (`invalidInput`) umbral −91 y −9, `AudioMinMS` 499 y 10001, `AudioMaxWaitMinutes` 61, y `ReelsEnabled=true` con `WaitMinutes=0`; acepta y relee −90/500/0 y −10/10000/60.
  - `TestDestinoConnectOn`: crear sin `ConnectOn` → `start`; crear con `audio` → `audio` en `DestinationByID` y `ListDestinations`; patch a `start`; valor `"luego"` → `invalidInput`; borrar el destino borra su fila (ON DELETE CASCADE).
- [ ] **Step 2: Run** `go test ./internal/store/ -run 'Reels|ConnectOn'` → FAIL (campos inexistentes).
- [ ] **Step 3: Implement.** Migración idempotente en el estilo de 0011: tabla `url_source_reels(id=1 CHECK, enabled 0|1 DEFAULT 0, threshold_db INTEGER DEFAULT -50 CHECK BETWEEN -90 AND -10, min_ms DEFAULT 2000 CHECK BETWEEN 500 AND 10000, max_wait_minutes DEFAULT 5 CHECK BETWEEN 0 AND 60)` + `INSERT OR IGNORE`; tabla `destination_connect(destination_id INTEGER PRIMARY KEY REFERENCES destinations(id) ON DELETE CASCADE, connect_on TEXT NOT NULL CHECK (connect_on IN ('start','audio')))`. Lectura con `LEFT JOIN destination_connect` en las dos consultas de destinos (`coalesce(dc.connect_on,'start')`). Escritura en `SaveURLSourceSettings` dentro de la misma transacción; en create/patch de destinos, `INSERT … ON CONFLICT(destination_id) DO UPDATE`. `SchemaVersion = 12`.
- [ ] **Step 4: Run** `go test ./internal/store/` → PASS.
- [ ] **Step 5: Commit** `feat(store): ajustes de reels y momento de conexión por destino`.

### Task 2: ffmpeg — formato fijo y reproducción de un reel

**Files:**
- Modify: `internal/pull/runner.go`
- Test: `internal/pull/runner_test.go`

**Interfaces:**
- Produces:
  - `Encode.Fixed bool` — formato de salida común (solo sesiones con reels).
  - `func FixedSize(maxHeight int) (w, h int)` — 16:9 con ancho y alto pares; `0` → 1080.
  - `OpenSpec.Reel bool` (Media es la ruta del archivo) y `OpenSpec.ReelSilent bool` (el archivo no trae audio: generar silencio).
  - `func (f FFmpeg) HasAudio(ctx context.Context, path string) bool` — ejecuta `ffmpeg -hide_banner -i path` y busca `Audio:` en stderr.

- [ ] **Step 1: Write the failing tests**
  - `TestFixedSize`: 1080→1920×1080, 720→1280×720, 0→1920×1080, 480→854×480 (par), 2160→3840×2160.
  - `TestArgsFormatoFijo`: con `Encode{Kbps:6800,KeyframeSeconds:2,MaxHeight:1080,Fixed:true}` los args contienen `scale=1920:1080:force_original_aspect_ratio=decrease`, `pad=1920:1080`, `fps=30`, `-c:a aac`, `-b:a 160k`, `-ar 48000`, `-ac 2`, `-colorspace bt709`, `-color_primaries bt709`, `-color_trc bt709`, `-color_range tv`, `-level:v 4.1`; y NO contienen `-c:a copy` ni `min(ih,`.
  - `TestArgsReel`: con `Reel:true` el filtro incluye fondo `boxblur` + `overlay` centrado a 1920×1080, `fps=30`; con `ReelSilent:true` hay una entrada `-f lavfi -i anullsrc=r=48000:cl=stereo` mapeada como audio y `-shortest`; sin él se mapea `0:a:0`. Un reel no lleva `-rw_timeout` ni `-copyts`.
  - `TestCabecerasIgualesEntreReelYDirecto` (necesita ffmpeg): genera con lavfi un reel vertical 720×1280 a 25 fps con audio 44,1 kHz mono, y un «directo» 1280×720 a 60 fps con etiquetas bt601 (`-colorspace smpte170m`) y audio 44,1 kHz estéreo; abre ambos con `FFmpeg{}` (`Reel` / formato fijo, `MaxHeight:720`); lee las primeras etiquetas con `newDemuxer` y exige que el AVC sequence header y el AAC sequence header sean **byte a byte iguales**.
  - `TestHasAudio` (necesita ffmpeg): archivo con audio → true; sin audio → false; ruta inexistente → false.
- [ ] **Step 2: Run** `go test ./internal/pull/ -run 'FixedSize|FormatoFijo|Reel|Cabeceras|HasAudio'` → FAIL.
- [ ] **Step 3: Implement** en `runner.go`: rama `Fixed` en `encodeArgs` (filtro scale+pad con `out_color_matrix=bt709:out_range=tv`, `fps=30`, `setsar=1`, `format=yuv420p`; nivel 4.1 hasta 1080, 5.0 hasta 1440, 5.1 por encima; etiquetas de color; audio AAC) y la rama de reel en `args` (filtro complejo fondo desenfocado + primer plano, mismas opciones de video que `Fixed`). `Fixed` sin reel conserva `-copyts` y `entrada()` como hoy.
- [ ] **Step 4: Run** `go test ./internal/pull/` → PASS (incluidos los tests actuales sin cambios).
- [ ] **Step 5: Commit** `feat(pull): formato fijo de salida y reproducción de reels con ffmpeg`.

### Task 3: ffmpeg — medición del nivel de audio

**Files:**
- Create: `internal/pull/audiolevel.go`
- Modify: `internal/pull/runner.go`
- Test: `internal/pull/audiolevel_test.go`, `internal/pull/runner_test.go`

**Interfaces:**
- Produces:
  - `type AudioLevel struct { PTS time.Duration; RMSdB float64 }` (silencio digital = `math.Inf(-1)`).
  - `OpenSpec.OnAudioLevel func(AudioLevel)` — nil = sin medición (args idénticos a hoy).
  - `type levelParser struct{…}`; `func (p *levelParser) Write(b []byte) (int, error)` — `io.Writer` para el stderr de ffmpeg: extrae pares `pts_time:` / `lavfi.astats.Overall.RMS_level=` y llama a `OnAudioLevel`; el resto de líneas va al `tailBuffer` (los errores se siguen explicando igual).

- [ ] **Step 1: Write the failing tests**
  - `TestLevelParser`: alimentado con líneas reales de `ametadata=print` partidas en trozos arbitrarios (incluido `-inf` y un número negativo con decimales) produce los `AudioLevel` esperados en orden; una línea de error ajena acaba en el tail.
  - `TestArgsMideAudio`: con `OnAudioLevel` no nil, los args añaden una segunda salida `-map <audio> -af aresample=48000,asetnsamples=n=4800:p=0,astats=metadata=1:reset=1,ametadata=print:key=lavfi.astats.Overall.RMS_level -f null -`, `-loglevel info` y `-nostats`; con una sola entrada mapea `0:a:0`, con dos `1:a:0`.
  - `TestMedicionDetectaElInicioDelAudio` (ffmpeg), dos subtests `una_entrada` y `dos_entradas_copyts`: muestra de 8 s con 3 s de silencio digital y luego un tono de 440 Hz (en el caso de dos entradas, HLS de video y de audio separados como en `TestFFmpegJuntaVideoYAudioSeparadosSincronizados`). Exige que el primer `AudioLevel` con `RMSdB > -50` tenga un `PTS` que, convertido con `ptsToFLV` (ver Task 4), quede a ≤150 ms del timestamp FLV del primer frame de audio no silencioso de la salida principal (medido en el FLV: primer frame de audio con timestamp ≥ 3000 ms rebasado al primer timestamp de la salida).
- [ ] **Step 2: Run** `go test ./internal/pull/ -run 'LevelParser|MideAudio|Medicion'` → FAIL.
- [ ] **Step 3: Implement** `levelParser` y la segunda salida en `args`; en `Open`, si hay `OnAudioLevel`, `cmd.Stderr = &levelParser{…, tail: stderr}`.
- [ ] **Step 4: Run** `go test ./internal/pull/` → PASS.
- [ ] **Step 5: Commit** `feat(pull): medir el nivel RMS del audio del directo`.

### Task 4: Detección del inicio del audio y búfer del directo (lógica pura)

**Files:**
- Create: `internal/pull/audiogate.go`, `internal/pull/livebuffer.go`
- Test: `internal/pull/audiogate_test.go`, `internal/pull/livebuffer_test.go`

**Interfaces:**
- Consumes: `AudioLevel` (Task 3), `relay.Message`.
- Produces:
  - `type audioGate struct{…}`; `func newAudioGate(thresholdDB float64, min time.Duration) *audioGate`; `func (g *audioGate) feed(l AudioLevel) (onset time.Duration, ok bool)` — `ok` una sola vez; `onset` = PTS del inicio del tramo continuo por encima del umbral que alcanzó `min`.
  - `func ptsToFLV(pts time.Duration, firstPTS time.Duration, firstFLV uint32) uint32` — mapea el reloj de la medición al de los timestamps FLV de entrada (antes de `timeline`), anclando el primer nivel recibido con el primer timestamp de audio FLV.
  - `type liveBuffer struct{…}`; `func newLiveBuffer(keep time.Duration) *liveBuffer`; `func (b *liveBuffer) push(m *relay.Message)`; `func (b *liveBuffer) from(ts uint32) []*relay.Message` — devuelve los últimos sequence headers de video y audio seguidos de todo desde el keyframe de video más reciente con timestamp ≤ `ts` (o el más antiguo guardado si no hay ninguno anterior); vacía el búfer.
  - `func bufferKeep(keyframe, min time.Duration) time.Duration` = `keyframe + min + 2*time.Second`, con mínimo 3 s.

- [ ] **Step 1: Write the failing tests**
  - `TestAudioGateIgnoraPicos`: −inf ×20, un nivel −20 de 100 ms, −inf ×10, luego −30 sostenido 2,1 s → `onset` = PTS del inicio del tramo sostenido, no del pico.
  - `TestAudioGateSuenaDesdeElPrincipio`: primer nivel ya −20 y sostenido → `onset` = PTS del primer nivel; un `feed` posterior no vuelve a dar `ok`.
  - `TestAudioGateUmbral`: −50,5 sostenido con umbral −50 → nunca `ok`.
  - `TestPtsToFLV`: ancla pts 3601,2 s ↔ FLV 3601200 ms (caso `-copyts`) y pts 0,05 s ↔ FLV 0 (caso una entrada).
  - `TestLiveBufferDesdeElKeyframeAnterior`: keyframes cada 2 s; `from(5100)` empieza con los dos sequence headers y luego el keyframe de 4000; `from(100)` cuando lo más antiguo es el keyframe de 2000 → empieza en 2000.
  - `TestLiveBufferDescartaLoViejo`: con `keep` 3 s y 20 s empujados, conserva desde el keyframe anterior a `último−keep`, y la memoria no crece (longitud acotada).
- [ ] **Step 2: Run** `go test ./internal/pull/ -run 'AudioGate|PtsToFLV|LiveBuffer'` → FAIL.
- [ ] **Step 3: Implement** los dos archivos.
- [ ] **Step 4: Run** → PASS.
- [ ] **Step 5: Commit** `feat(pull): detección del inicio del audio y búfer del directo`.

### Task 5: Motor — destinos diferidos hasta el audio

**Files:**
- Modify: `internal/relay/engine.go`, `internal/sinks/factory.go`, `cmd/splitstream/main.go` (SinkProvider, ~línea 402), `internal/pull/supervisor.go` (interfaz `Engine`)
- Test: `internal/relay/engine_test.go`, `internal/sinks/factory_test.go`

**Interfaces:**
- Produces:
  - `type SinkPhase int`; `const (PhaseAll SinkPhase = iota; PhaseBeforeAudio; PhaseAtAudio)`.
  - `type SinkRequest struct { SessionID int64; Phase SinkPhase; RecordAtAudio bool }`; `type SinkProvider func(SinkRequest) ([]*Sink, error)` (cambia la firma actual).
  - `type URLSessionOpts struct { HoldForAudio bool; RecordAtAudio bool }`; `func (e *Engine) StartURLSession(opts URLSessionOpts) error`.
  - `func (e *Engine) ReleaseAudio()` — idempotente; sin sesión o sin `HoldForAudio` no hace nada; construye `PhaseAtAudio` y hace `AddSink` de cada uno; registra el evento `audio_release`.
  - `LiveSession` gana `AudioPending bool` y `RecordAtAudio bool`.
  - `func (f *Factory) BuildEnabledWhere(ctx context.Context, keep func(store.Destination) bool) ([]*relay.Sink, error)`; `BuildEnabled` pasa a ser `BuildEnabledWhere(ctx, nil)`.
  - `pull.Engine` interfaz: `StartURLSession(relay.URLSessionOpts) error`, `ReleaseAudio()`.
- Regla del provider en `main.go`: destinos — `PhaseAll`: todos los habilitados; `PhaseBeforeAudio`: `ConnectOn==start`; `PhaseAtAudio`: `ConnectOn==audio`. Grabación — se incluye en `PhaseAll`, en `PhaseBeforeAudio` si `!RecordAtAudio`, y en `PhaseAtAudio` si `RecordAtAudio`.

- [ ] **Step 1: Write the failing tests**
  - `TestSesionURLConEsperaDeAudio`: provider falso que anota las `SinkRequest`; `StartURLSession({HoldForAudio:true})` pide solo `PhaseBeforeAudio` y `Session().AudioPending==true`; `ReleaseAudio()` pide `PhaseAtAudio`, añade sus sinks y deja `AudioPending=false`; un segundo `ReleaseAudio()` no pide nada.
  - `TestSesionSinEsperaPideTodo`: `StartLocalSession`, `OnPublishStart` y `StartURLSession({})` piden `PhaseAll`; `ReleaseAudio()` no hace nada.
  - `TestBuildEnabledWhere`: con tres destinos (uno deshabilitado, uno `audio`) y `keep` por `ConnectOn==audio` construye solo el habilitado `audio`.
- [ ] **Step 2: Run** `go test ./internal/relay/ ./internal/sinks/ -run 'EsperaDeAudio|SinEspera|BuildEnabledWhere'` → FAIL.
- [ ] **Step 3: Implement**; adaptar los llamantes existentes (`StartURLSession()` en el supervisor → `StartURLSession(relay.URLSessionOpts{})` por ahora; tests que usan la firma vieja del provider) y la regla del provider en `main.go`.
- [ ] **Step 4: Run** `go build ./... && go test ./...` → PASS.
- [ ] **Step 5: Commit** `feat(relay): destinos que se conectan al iniciar el audio`.

### Task 6: Reproductor de reels

**Files:**
- Create: `internal/pull/reels.go`
- Test: `internal/pull/reels_test.go`

**Interfaces:**
- Consumes: `Runner`, `OpenSpec.Reel/ReelSilent` (Task 2), `newDemuxer`.
- Produces:
  - `var reelExts = []string{".mp4", ".mov", ".m4v", ".mkv", ".webm"}`; `func ListReels(dir string) ([]string, error)` — rutas absolutas, orden por nombre, sin subcarpetas ni ocultos (`.` inicial).
  - `type reelPlayer struct { runner Runner; dir string; encode Encode; hasAudio func(string) bool; emit func(ctx context.Context, m *relay.Message) bool; events EventFunc; onReel func(name string) }`.
  - `func (p *reelPlayer) run(ctx context.Context) error` — bucle: lista, reproduce cada reel (cada uno un `timeline.newSegment()` vía `emit`), vuelve a listar al acabar la vuelta; un reel que falla o no da video → evento `warn` `url_source_reel_error` y sigue; una vuelta entera sin video (o carpeta vacía) → evento `error` `url_source_reels_failed` y devuelve `errNoReels`; `ctx` cancelado → devuelve `nil` tras recoger ffmpeg. `emit` devuelve false si hay que parar.
  - `var errNoReels = errors.New("ningún reel dio video")`.

- [ ] **Step 1: Write the failing tests** (con `fakeRunner` extendido para responder a `spec.Reel` y a modos por ruta)
  - `TestListReels`: en un tempdir con `b.MP4`, `a.mov`, `c.txt`, `.oculto.mp4` y una subcarpeta `d/e.mp4` → `[a.mov, b.MP4]`.
  - `TestReelsEnBucleYRelistado`: dos reels; tras la primera vuelta se añade un tercero; la secuencia de `onReel` es `a, b, a, b, c…`.
  - `TestReelRotoSeSalta`: `a` en modo `dead`, `b` ok → evento `url_source_reel_error` con el nombre de `a` y siguen saliendo frames de `b`.
  - `TestReelsTodosRotos`: todos `dead` → `run` devuelve `errNoReels` y emite `url_source_reels_failed`.
  - `TestReelSinAudioPideSilencio`: `hasAudio` devuelve false para `a` → el `OpenSpec` recibido tiene `ReelSilent:true`.
- [ ] **Step 2: Run** `go test ./internal/pull/ -run 'Reels|Reel'` → FAIL.
- [ ] **Step 3: Implement** `reels.go`.
- [ ] **Step 4: Run** `go test -race ./internal/pull/` → PASS.
- [ ] **Step 5: Commit** `feat(pull): reproductor de reels en bucle`.

### Task 7: Supervisor — reels, espera del audio y cambio al directo

**Files:**
- Modify: `internal/pull/supervisor.go` (puede partirse: `internal/pull/salida.go` para el camino de salida compartido)
- Test: `internal/pull/supervisor_test.go`

**Interfaces:**
- Consumes: Tasks 3–6.
- Produces:
  - `Config` gana `Reels *ReelsConfig` (nil = sin reels) y `Audio *AudioWait` (nil = no se mide el audio).
  - `type ReelsConfig struct { Dir string }`; `type AudioWait struct { ThresholdDB float64; Min time.Duration; MaxWait time.Duration; RecordAtAudio bool }` (`MaxWait` 0 = sin límite).
  - `Deps.HasAudio func(path string) bool` (en producción `FFmpeg.HasAudio`; nil en tests = siempre true).
  - `const StateReels State = "reels"`; `Status` gana `Reel string \`json:"reel,omitempty"\`` y `AwaitingAudio bool \`json:"awaiting_audio"\``.
  - Eventos nuevos: `url_source_audio_start` (info), `url_source_audio_timeout` (warn), `url_source_reel_error`, `url_source_reels_failed`.
- Comportamiento (del diseño, §Flujo): con `Reels` y al menos un reel listado → `StartURLSession({HoldForAudio:true, RecordAtAudio: Audio.RecordAtAudio})` enseguida y reproductor en marcha; si no, la sesión se abre al encontrar el directo, con `HoldForAudio: Audio != nil`. Con directo y `Audio != nil` sin audio aún: `OpenSpec.OnAudioLevel` alimenta el `audioGate`; con reels, la salida del directo va al `liveBuffer` (`bufferKeep(KeyframeSeconds, Min)`); sin reels, va a la salida como hoy. Al `onset` (o al vencer `MaxWait` con directo abierto, contado solo con fuente abierta y reiniciado al cambiar de fuente): cancelar y esperar al reproductor, `newSegment`, emitir `liveBuffer.from(ptsToFLV(onset…))`, `Engine.ReleaseAudio()`, seguir como hoy. Un directo que cae antes del audio vuelve a la espera con los reels sonando y plazo `max(WaitLive original, caída+EndGrace)`. Tras el audio no se vuelve a medir ni a los reels. `errNoReels` → seguir como sin reels (la sesión ya abierta sigue esperando el directo).
- El camino de salida (timeline + pacer + `OnMessage`) es uno solo, compartido por reels y directo, y nunca lo usan dos goroutines a la vez.

- [ ] **Step 1: Write the failing tests** (reloj y runner falsos; el `fakeRunner` gana un modo que llama a `OnAudioLevel` con silencio y, a partir de un frame dado, con −20 dB)
  - `TestReelsHastaElAudio`: con reels y directo que suena a los 3 s de abrirse: la sesión se abre antes de que el directo esté en vivo, `Status.State==reels` con `Reel` relleno, luego `AwaitingAudio==true`, después `ReleaseAudio` llamado una vez, `State==live`, y el primer mensaje del directo emitido es un keyframe con timestamp de entrada ≤ onset; los timestamps de salida nunca retroceden en todo el recorrido.
  - `TestAudioMaxEspera`: directo siempre en silencio, `MaxWait` 2 s → evento `url_source_audio_timeout` y `ReleaseAudio` tras 2 s con fuente abierta.
  - `TestSinReelsLosDestinosEsperanElAudio`: `Reels:nil`, `Audio` no nil → la sesión se abre al encontrar el directo con `HoldForAudio:true`, los frames salen desde el principio y `ReleaseAudio` llega al detectar el audio.
  - `TestSinReelsNiEsperaComoHoy`: `Reels:nil`, `Audio:nil` → `OpenSpec.OnAudioLevel==nil` y `StartURLSession` con opciones vacías.
  - `TestDirectoCaeAntesDelAudio`: el directo se cae en silencio → los reels siguen, el plazo pasa a `caída+EndGrace` aunque `WaitLive` venciera antes, y al volver el directo con audio se cambia.
  - `TestPrerollNoDisparaCongelamiento`: con `StallTimeout` 3 s y un preroll de 4 s, tras el cambio no hay `url_source_lost` en 10 s de directo sano.
  - `TestStopDuranteLosReels` (`-race`): Stop con reels sonando y directo en espera vuelve en < 2 s, cierra la sesión (`OnPublishEnd`) y los dos runners quedan recogidos.
- [ ] **Step 2: Run** `go test ./internal/pull/ -run 'Reels|AudioMax|Esperan|ComoHoy|CaeAntes|Preroll|StopDurante'` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test -race ./internal/pull/` → PASS (también todos los tests actuales del supervisor).
- [ ] **Step 5: Commit** `feat(pull): reels de espera y cambio al directo al iniciar el audio`.

### Task 8: API y configuración

**Files:**
- Modify: `internal/config/config.go` (`ReelsDir`), `cmd/splitstream/main.go` (crear la carpeta, pasar `ReelsDir` y `Deps.HasAudio`), `internal/httpapi/urlsource.go`, `internal/httpapi/destinations.go` (DTO y `applyHot`), `internal/httpapi/recording.go` (PATCH en caliente), `internal/httpapi/server.go` (deps)
- Test: `internal/httpapi/urlsource_test.go`, `internal/httpapi/destinations_test.go`, `internal/httpapi/recording_test.go`, `internal/config/config_test.go`

**Interfaces:**
- Consumes: Tasks 1, 5, 7.
- Produces (JSON):
  - Ajustes de la fuente por URL: `reels_enabled bool`, `audio_threshold_db int`, `audio_min_ms int`, `audio_max_wait_minutes int`. Un PUT sin estos campos conserva los valores guardados.
  - Respuesta de herramientas de la fuente por URL: `reels_dir string`, `reels_count int` (`len(pull.ListReels(dir))`, 0 si falla).
  - Destino: `connect_on: "start"|"audio"` en lectura, alta y PATCH.
  - Estado de la fuente: `reel`, `awaiting_audio` (del `pull.Status`).
- Start (`handleStartURLSource`): con `reels_enabled` → `cfg.Reels = &pull.ReelsConfig{Dir}` y `cfg.Encode` siempre presente con `Fixed:true` (aunque `transcode` esté apagado). `cfg.Audio` no nil si hay reels o algún destino habilitado con `connect_on=audio`; `RecordAtAudio = reels_enabled`.
- Caliente: `applyHot` no conecta un destino `audio` mientras `Session().AudioPending` (y si estaba conectado por edición, lo quita); el PATCH de grabación no arranca la grabación si `AudioPending && RecordAtAudio`.

- [ ] **Step 1: Write the failing tests**
  - `TestReelsDirPorDefecto`: `SPLITSTREAM_DB_PATH=/x/y/splitstream.db` → `ReelsDir=/x/y/reels`; con `SPLITSTREAM_REELS_DIR` gana la variable.
  - `TestURLSourceReelsAjustes`: PUT con los cuatro campos y GET los devuelve; PUT con `reels_enabled:true` y `wait_minutes:0` → 400; PUT antiguo sin los campos no los cambia.
  - `TestURLSourceStartConReels`: con un supervisor falso que captura `pull.Config`: reels activados y `transcode:false` → `Encode.Fixed==true`, `Reels.Dir` el configurado, `Audio.RecordAtAudio==true`; sin reels pero con un destino `audio` → `Audio` no nil, `Reels` nil, `RecordAtAudio==false`; sin ninguno → `Audio` nil.
  - `TestURLSourceToolsReels`: con dos videos en la carpeta → `reels_count:2` y `reels_dir`.
  - `TestDestinoConnectOnAPI`: alta y PATCH con `connect_on`, valor inválido → 400.
  - `TestApplyHotRespetaLaEsperaDelAudio`: motor falso con `AudioPending:true`; activar un destino `audio` no llama a `AddSink`; uno `start` sí.
  - `TestGrabacionEnCalienteEsperaElAudio`: `AudioPending && RecordAtAudio` → activar la grabación no llama a `AddSink`.
- [ ] **Step 2: Run** `go test ./internal/httpapi/ ./internal/config/` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go vet ./... && go test ./...` → PASS.
- [ ] **Step 5: Commit** `feat(httpapi): ajustes de reels, momento de conexión y carpeta de reels`.

### Task 9: Panel

**Files:**
- Modify: `web/src/components/FuenteURL.vue`, `web/src/components/DialogoDestino.vue`, `web/src/components/TarjetaDestino.vue`, `web/src/i18n/es.json`, `web/src/i18n/en.json` (y los tipos/cliente de API del panel donde se definan los DTO)

**Interfaces:**
- Consumes: JSON de Task 8.

- [ ] **Step 1: Implement** en `FuenteURL.vue`, dentro de Ajustes, la sección «Reels de espera»: interruptor «Emitir reels hasta que el directo tenga audio» (`reels_enabled`), carpeta (`reels_dir`, solo lectura) y «N videos» (`reels_count`; aviso si 0 con el interruptor activo), umbral (dB, −90…−10), duración mínima (s, 0,5…10, guardada en ms), tiempo máximo sin audio (min, 0…60, ayuda «0 = sin límite»). Con reels activos, el interruptor de recodificar se muestra activo y deshabilitado con la ayuda «Obligatorio con reels», y «Espera al iniciar» exige ≥1. Estado: chip «Reels» con el nombre del reel (`state=reels`) y «Directo encontrado, esperando audio» (`awaiting_audio`).
- [ ] **Step 2: Implement** en `DialogoDestino.vue` el selector «Conectar»: «Desde el inicio» / «Al iniciar el audio» (`connect_on`); en `TarjetaDestino.vue`, con `awaiting_audio` y destino `audio`, el estado «Esperando el audio». Textos en `es.json` y `en.json`.
- [ ] **Step 3: Run** `cd web && npm run build` (y `npm run lint`/tipos si el proyecto los tiene) → sin errores. Comprobar a mano en el panel de desarrollo, en escritorio y a 375 px, que la sección y el selector se ven y guardan.
- [ ] **Step 4: Commit** `feat(panel): reels de espera y conexión al iniciar el audio`.

### Task 10: Integración de punta a punta y documentación

**Files:**
- Modify: `test/integration/urlsource_test.go`, `README.md`, `README.es.md`, `docs/manual-de-usuario.md`

- [ ] **Step 1: Write the failing test** `TestURLSourceReelsEndToEnd` (ffmpeg real, mediamtx como en los tests vecinos): carpeta con un reel vertical generado (lavfi, 4 s, con audio) y un directo HLS servido por `httptest` con 6 s de silencio y luego tono; dos destinos RTMP locales, uno `start` y otro `audio`. Comprobar: el destino `start` recibe video antes de que el directo tenga audio; el `audio` no recibe nada hasta entonces y luego empieza con un keyframe; en el `start` los timestamps no retroceden y la resolución es 1920×1080 en todo el recorrido.
- [ ] **Step 2: Run** `go test ./test/integration/ -run ReelsEndToEnd` → FAIL; implementar los ajustes de cableado que falten; → PASS.
- [ ] **Step 3: Documentar** en los tres documentos: carpeta de reels y `SPLITSTREAM_REELS_DIR` (rutas de Homebrew y Docker), qué hacen los reels, formato fijo y 30 fps, el umbral y cuándo desactivar los reels (intro con música), el selector «Conectar» de cada destino y que la grabación con reels empieza al iniciar el audio.
- [ ] **Step 4: Run** `go vet ./... && go test -race ./... && (cd web && npm run build)` → PASS.
- [ ] **Step 5: Commit** `test,docs: reels de espera de punta a punta`.
