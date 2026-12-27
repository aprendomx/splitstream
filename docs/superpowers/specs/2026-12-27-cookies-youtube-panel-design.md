# Cookies de YouTube desde el panel (diseño corto)

**Por qué.** Cuando YouTube pide «confirmar que no eres un bot», la salida es que yt-dlp
consulte con una cuenta. Hasta la v1.3.0 solo se podía con `SPLITSTREAM_YTDLP_COOKIES`, que
obliga a tocar variables de entorno (y, con `brew services`, un LaunchAgent propio).

**Qué.** Ajustes → «Cookies de YouTube»: subir un `cookies.txt` (Netscape), ver la fecha y
cuántas son de YouTube, reemplazar y borrar. Nunca se devuelven al navegador.

**Decisiones (aprobadas en la conversación).**
- Validación al subir: 7 campos por línea (`#HttpOnly_` cuenta como cookie), al menos una de
  `youtube.com`, máximo 1 MiB. Los errores no citan el contenido.
- Cifradas con la master key en la tabla `ytdlp_cookies` (migración 0013), como los tokens.
  Cada consulta usa una copia temporal 0600 que se borra.
- La variable manda: con ella puesta el panel lo indica y PUT/DELETE responden 409.
- Fuera de los respaldos: la copia de VACUUM INTO borra la fila con `secure_delete` y vuelve
  a compactar.
- Subir o borrar quita la espera del bloqueo (`Supervisor.ReintentarYouTube`).
- El aviso de bloqueo añade «puede que hayan caducado» si hay cookies cargadas
  (`tools.youtube_cookies`).
- Aviso, sin bloquear, si el panel no va por HTTPS ni por localhost.
- Subir y borrar dejan evento `warn` (`youtube_cookies_uploaded` / `_deleted`).

**Alternativas descartadas.** Guardar el archivo en disco junto a la base (quedaría en claro
y en cualquier copia de la carpeta); incluirlas en el respaldo (se comparte con facilidad y
volver a exportarlas cuesta dos minutos).
