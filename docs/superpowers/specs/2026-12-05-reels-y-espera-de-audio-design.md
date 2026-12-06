# Reels de espera y destinos que esperan el audio — diseño

Fecha: 2026-12-05 · Versión prevista: v1.3.0 · Afecta a: fuente por URL (`internal/pull`), motor (`internal/relay`), destinos, panel.

## Intención

Los directos que retransmitimos con la fuente por URL no tienen una hora de inicio fija y muchos empiezan con una intro sin audio. Queremos que el programa sí tenga una hora fija: al pulsar **Iniciar** a la hora del programa, los destinos reciben de inmediato una lista de reels (de días anteriores) en bucle; cuando el directo empieza a sonar, se pasa a él y ya no se vuelve a los reels.

Además, cada destino decide cuándo se conecta: **desde el inicio** (reels, luego directo) o **al iniciar el audio** (solo el directo, sin reels ni intro). Esto sustituye a la idea de elegir qué destinos reciben reels: un solo video para todos, y lo único que cambia por destino es el momento en que se conecta.

## Objetivos

- Reels en bucle desde que se pulsa Iniciar hasta que el directo tiene audio.
- Detectar el inicio del audio del directo y cambiar a él sin perder las primeras palabras.
- Por destino: «desde el inicio» o «al iniciar el audio».
- Reels verticales encuadrados en 1920×1080 (o la resolución de salida).
- La detección de audio sirve también sin reels: los destinos «al iniciar el audio» esperan igualmente.

## No objetivos

- Distinguir voz de música, ni detectar el final de una canción. Si la intro tiene música, se considera audio: el usuario desactiva los reels para ese directo.
- Volver a los reels a mitad del directo (pausas, caída de la fuente). Una vez en el directo, el comportamiento es el actual: respaldo, gracia, fin de sesión.
- Reels con la ingesta RTMP (OBS) o la cámara del navegador: solo la fuente por URL.
- Subir reels desde el panel, ordenarlos o elegirlos uno a uno: se usa una carpeta.

## Anti-objetivos (aunque funcione, sería un fracaso)

- Que YouTube corte o reinicie la emisión en el cambio de reel a directo (cambio de resolución, códec o saltos de tiempo).
- Que se pierda el arranque del directo (las primeras palabras).
- Romper el cambio a la fuente de respaldo o la detección de congelamiento actuales.
- Que un destino «al iniciar el audio» se quede fuera todo el programa porque el directo nunca superó el umbral.

## Cómo funciona hoy (lo que se toca)

- `pull.Supervisor.run`: `waitFirst` consulta las fuentes cada `PollInterval` (30 s) durante `WaitLive` (30 min); al encontrar una en vivo, `Engine.StartURLSession()` abre la sesión y construye los sinks (`SinkProvider` → `factory.BuildEnabled` + grabación). Después, `play` reenvía la fuente con `pacer` (ritmo real) y `timeline` (continuidad de tiempos entre segmentos), con failover.
- `pull.FFmpeg`: un ffmpeg por fuente; con `Encode` recodifica con libx264 CBR (`-nal-hrd cbr`), fotograma clave fijo. Ya admite dos entradas (video y audio HLS separados).
- `relay.Engine.AddSink` arranca un sink a mitad de sesión; el sink descarta hasta el primer keyframe, manda el preámbulo y rebasa los tiempos (`timebase`). Es lo que permite conectar un destino tarde.

## Enfoques considerados

1. **Dos ffmpeg y el cambio en Go (elegido).** Un ffmpeg recodifica los reels uno tras otro; en paralelo, otro ffmpeg abre el directo, lo recodifica y mide el audio. Go guarda los últimos segundos del directo y, al detectar audio, cambia desde el keyframe anterior al primer sonido. Reutiliza pacer, timeline y failover; no pierde el arranque. Coste: dos recodificaciones simultáneas durante la espera (libx264 va a ~18× tiempo real en Apple Silicon: hay margen).
2. **Un solo ffmpeg que mezcla** (dos entradas y `streamselect` controlado en caliente). Una sola recodificación, corte perfecto; pero cualquier caída o failover del directo obliga a reiniciar todo el ffmpeg, reels incluidos, y el control en caliente es frágil. Descartado.
3. **Detectar sin recodificar y abrir después.** Menos CPU, pero abrir un HLS de YouTube tarda 3–8 s: se pierde siempre el arranque. Descartado.

El usuario eligió el 1.

## Diseño

### Flujo de una sesión

1. **Iniciar.** Si los reels están activados y la carpeta tiene al menos un video válido, la sesión se abre en el motor de inmediato (`StartURLSession`) y empiezan los reels. Se conectan solo los destinos «desde el inicio». Si los reels están desactivados (o la carpeta está vacía), la sesión se abre como hoy, al encontrar el directo.
2. **Espera.** Se consultan las fuentes como hoy (`PollInterval`, `WaitLive`). Si vence `WaitLive` (contado desde Iniciar) sin directo, la sesión termina (también los reels) con el evento actual `url_source_none_live`. Con los reels activados, `WaitLive` debe ser al menos 1 minuto (el panel y la API rechazan 0, que hoy significa «no esperar»).
3. **Directo encontrado, sin audio aún.** Se abre la fuente con recodificación (mismos parámetros que la salida de los reels) y con medición de audio. Su salida no va a los destinos: va a un búfer en memoria que guarda desde el último keyframe hasta ahora, con al menos los últimos `prerollSegundos` (por defecto 3 s) completos desde un keyframe. Los reels siguen saliendo.
4. **Inicio del audio.** Cuando el nivel del audio supera el umbral durante la duración mínima, se registra el instante del primer sonido (el inicio del tramo que superó el umbral, no el final de la detección). Entonces:
   - se corta el reel en curso (corte seco);
   - se empieza a emitir el directo desde el keyframe más cercano anterior a ese instante, sacado del búfer, como un segmento nuevo de `timeline` (continuidad de tiempos) y al ritmo del `pacer`;
   - se conectan los destinos «al iniciar el audio» (y la grabación);
   - evento `url_source_audio_start`.
5. **Directo.** Igual que hoy: congelamiento, respaldo, regreso a la principal, gracia y fin. No se vuelve a los reels ni se vuelve a medir el audio para decidir nada.

Sin reels activados, los pasos 3–4 ocurren igual si hay algún destino «al iniciar el audio»: la sesión se abre al encontrar el directo, los destinos «desde el inicio» reciben la intro y los que esperan se conectan al detectar audio. Si no hay ningún destino que espere y no hay reels, no se mide el audio (comportamiento actual, sin coste extra).

**Tiempo máximo sin audio.** Si el directo lleva `audioMaxEspera` (por defecto 5 min, configurable 0–60; 0 = sin límite) en vivo sin superar el umbral, se actúa como si hubiera empezado el audio: se pasa al directo y se conectan los destinos que esperan. Evento `url_source_audio_timeout`.

**Si el directo se cae antes del audio** (mientras suenan los reels): se descarta el búfer, se sigue con los reels y se vuelve a consultar/elegir fuente como en la espera. `audioMaxEspera` cuenta solo el tiempo con una fuente en vivo abierta, y se reinicia al cambiar de fuente. El plazo de fin pasa a ser el más tardío entre el `WaitLive` original y «caída + `EndGrace`», para que un directo que se cae en el minuto 29 no termine la sesión en el minuto 30.

### Reels

- **Carpeta:** `SPLITSTREAM_REELS_DIR`, por defecto `reels/` junto a la base de datos (como `recordings/`): con Homebrew, `$(brew --prefix)/var/splitstream/reels`; en Docker, dentro del volumen de datos. Se crea si no existe al arrancar.
- **Listado:** archivos con extensión `.mp4`, `.mov`, `.m4v`, `.mkv`, `.webm` (sin distinguir mayúsculas), sin subcarpetas, ordenados por nombre. Se vuelve a listar al terminar cada vuelta, así que añadir o quitar archivos se nota en la siguiente vuelta sin reiniciar.
- **Reproducción:** un ffmpeg por reel, en secuencia, en bucle. Un archivo que ffmpeg no puede abrir o que termina sin dar video se salta y se registra un aviso (`url_source_reel_error`), sin parar la sesión. Si en una vuelta completa ningún reel da video, se dejan los reels y se sigue como si estuvieran desactivados (evento de error), para no quedar en un bucle de fallos.
- **Encuadre:** se escala para caber en el cuadro de salida y se rellena con el mismo video ampliado y desenfocado de fondo. Vale igual para verticales, cuadrados y horizontales de otra proporción.
- **Audio:** se usa el de cada reel. Un reel sin pista de audio lleva silencio generado, porque la salida debe tener siempre audio.
- **Formato de salida común (sesiones con reels activados).** Hoy la recodificación solo reduce la altura (`scale=-2:'min(ih,N)'`), conserva la proporción y los fps de la fuente y copia el audio (`-c:a copy`). Eso no basta: en el cambio de reel a directo la cabecera de video y de audio tiene que mantenerse. Por eso, **solo cuando los reels están activados**, toda la sesión (reels, directo y fuentes de respaldo) sale con un formato fijo:
  - video H.264 libx264 con los parámetros de `pull.Encode` (bitrate, keyframe), tamaño fijo 16:9 de `MaxHeight` (1920×1080 para 1080, 1280×720 para 720…), **30 fps** (decisión del usuario: un directo a 60 fps sale a 30);
  - el directo se escala para caber y se rellena con barras negras (normalmente ya es 16:9 y no hay barras); los reels, con el fondo desenfocado;
  - audio recodificado a AAC 48 kHz estéreo, 160 kbps;
  - perfil, nivel y etiquetas de color fijados explícitamente en los argumentos del codificador, para que el SPS/PPS de reels y directo coincida byte a byte aunque la fuente traiga otras etiquetas de color. Un test compara la cabecera (AVC sequence header y AAC sequence header) de un reel y de un directo generados con `lavfi` con propiedades distintas.

  Sin reels activados, la recodificación sigue exactamente como hoy (no cambia `TestURLSourceTranscodeEndToEnd`). Con los reels activados, la recodificación se activa sola aunque el interruptor esté apagado (el panel lo muestra así).
- **Ritmo:** los reels pasan por el mismo `pacer` y `timeline` que el directo (cada reel es un segmento nuevo), así que no hay saltos de tiempo entre reels ni al cambiar al directo.

### Detección del audio

- `silencedetect` no sirve tal cual: su `d` es la duración mínima del *silencio*, y cualquier chasquido de 0,1 s cierra el silencio inicial. En su lugar, mientras se espera el audio, el ffmpeg del directo mide el nivel **RMS** del audio en ventanas cortas (por ejemplo `astats` con `ametadata=print`, ventanas de ~100 ms) y lo reporta con su marca de tiempo; la decisión se toma en Go.
- Regla: el audio empieza cuando el RMS se mantiene por encima del **umbral** durante la **duración mínima** seguida (los picos breves se ignoran). El instante del primer sonido es el inicio de ese tramo. Si el directo ya suena desde su primera ventana, cuenta desde el principio.
- Parámetros ajustables en la tarjeta: **umbral** (RMS, por defecto −50 dB, rango −90 a −10) y **duración mínima** (por defecto 2 s, rango 0,5–10).
- **Búfer del directo:** debe cubrir intervalo de keyframe + duración mínima + retraso de detección, con margen; se dimensiona a partir de esos valores, no fijo a 3 s (`prerollSegundos` del flujo es el mínimo).
- Los tiempos de la medición y los del FLV de salida deben mapearse al mismo reloj para elegir el keyframe correcto. Ojo: `-copyts` solo se usa cuando video y audio vienen de manifiestos separados; con una sola entrada los tiempos empiezan cerca de 0. El mapeo debe cubrir ambos casos, con un test por caso.

### Destinos

- Nuevo ajuste por destino: **Conectar** → «Desde el inicio» (por defecto, comportamiento actual) o «Al iniciar el audio». Se guarda en la base (migración 0012, tabla aparte o columna, siguiendo el estilo idempotente de las migraciones existentes).
- `SinkProvider` construye en el inicio de sesión solo los «desde el inicio». Los «al iniciar el audio» se construyen y añaden con `Engine.AddSink` en el paso 4. Hace falta una forma de que el supervisor pida al motor «conecta ahora los que esperan el audio».
- En sesiones que no son de la fuente por URL (OBS, cámara), el ajuste no aplica: todos los destinos activos se conectan al inicio.
- Si un destino «al iniciar el audio» se activa o edita durante la sesión, se respeta su momento: antes del audio no se conecta; después, se conecta enseguida.
- **Grabación:** con los reels activados, empieza al iniciar el audio: graba el programa, no los reels (decisión del usuario). Sin reels, empieza al inicio de la sesión, como hoy, y no provoca por sí sola la medición del audio. Si se activa la grabación a mitad de una sesión con reels antes del audio, espera al audio.

### Panel

- Tarjeta de la fuente por URL → Ajustes, sección nueva **Reels de espera**: interruptor «Emitir reels hasta que el directo tenga audio», ruta de la carpeta (solo lectura) y número de videos encontrados, umbral (dB), duración mínima (s) y tiempo máximo sin audio (min).
- Estado de la tarjeta: nuevo estado visible **«Reels»** (emitiendo reels, con el nombre del reel en curso) y, con fuente en vivo sin audio, «Directo encontrado, esperando audio».
- Cada destino: selector **Conectar: Desde el inicio / Al iniciar el audio**. Mientras se espera el audio, esos destinos se muestran como «esperando el audio».
- Textos en `es.json` y `en.json`.

### Configuración

- `SPLITSTREAM_REELS_DIR` (nueva).
- Ajustes de la fuente por URL (en base): reels activados, umbral, duración mínima, tiempo máximo sin audio.
- Documentar en README, README.es y el manual de usuario.

## Restricciones

- Go 1.26, sin dependencias nuevas (ffmpeg externo, como hoy).
- Mantener en verde los 7 jobs de la CI y los tests de integración existentes (`TestURLSourceTranscodeEndToEnd`).
- Las pruebas no deben depender de YouTube: fuentes y reels generados con ffmpeg (`lavfi`), como los tests actuales.

## Lo que queda al constructor

- La estructura interna (un tipo «reproductor de reels», el búfer del directo, cómo se integra en `Supervisor.run`).
- Cómo el supervisor pide al motor conectar los destinos que esperan (método nuevo en `Engine`, filtro en el `SinkProvider`, etc.).
- Precarga del siguiente reel para reducir el hueco entre reels, si hace falta.
- Forma exacta de la migración 0012.
- El mapeo de tiempos de `silencedetect` al keyframe del búfer.
