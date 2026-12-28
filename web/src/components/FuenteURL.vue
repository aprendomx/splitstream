<script setup>
import { ref, computed, watch, onMounted, onUnmounted } from 'vue'
import { useQuasar } from 'quasar'
import { api, ApiError } from '@/api'
import { iVincular, iMas, iBorrar, iPlegar, iDesplegarSeccion, iAlAire, iTerminar, iAviso, iAjustes } from '@/iconos'
import { t, formatearFecha } from '@/i18n'
import ChipEstado from '@/components/ChipEstado.vue'

// La fuente por URL: Splitstream va a buscar el video (un directo de YouTube, un HLS, un
// RTMP ajeno) en vez de esperar a OBS, con una lista de respaldo en orden de prioridad.
//
// El formulario y el estado van separados a propósito: el estado se refresca cada pocos
// segundos y, si se pisara el formulario con lo que devuelve el servidor, cada refresco
// borraría lo que el usuario está escribiendo.
const emit = defineEmits(['esperando-audio'])
const $q = useQuasar()
const form = ref(null)
const run = ref(null)
const tools = ref({ ffmpeg: true, yt_dlp: true })
const guardando = ref(false)
const accion = ref(false)
const cambios = ref(false)
const abierto = ref(false)
let temporizador = null

const ALTURAS = [480, 720, 1080, 1440]

// Con reels el servidor exige recodificar y esperar al menos 1 minuto: la interfaz lo
// refleja en vez de dejar que el guardado falle.
const conReels = computed(() => Boolean(form.value?.reels_enabled))
const recodifica = computed(() => conReels.value || Boolean(form.value?.transcode))
// audio_min_ms viaja en milisegundos; en pantalla son segundos.
// Se escribe en un texto local y se aplica al salir del campo o con Enter: acotar en cada
// tecla cambiaba «0.7» a «0» a medio teclear.
const duracionTxt = ref('')
watch(() => form.value?.audio_min_ms, (ms) => { duracionTxt.value = String((ms ?? 0) / 1000) }, { immediate: true })
function aplicarDuracion() {
  const n = Number(duracionTxt.value)
  // Campo vacío o inválido: se conserva el valor anterior; nunca se manda 0 ms.
  if (duracionTxt.value === '' || duracionTxt.value == null || !Number.isFinite(n)) {
    duracionTxt.value = String((form.value.audio_min_ms ?? 0) / 1000)
    return
  }
  form.value.audio_min_ms = Math.min(10000, Math.max(500, Math.round(n * 1000)))
  duracionTxt.value = String(form.value.audio_min_ms / 1000)
  marcar()
}
function alternarReels(on) {
  if (on && !(form.value.wait_minutes >= 1)) form.value.wait_minutes = 1
  marcar()
}

// Los destinos «al iniciar el audio» esperan mientras el motor los retenga (toda la espera,
// no solo con un directo abierto).
watch(() => Boolean(run.value?.audio_pending), (v) => emit('esperando-audio', v), { immediate: true })

function aplicarRespuesta(r, conFormulario) {
  run.value = r.run
  tools.value = r.tools
  if (conFormulario) {
    form.value = JSON.parse(JSON.stringify(r.settings))
    cambios.value = false
  }
}

async function cargar(conFormulario = false) {
  try {
    aplicarRespuesta(await api.fuenteURL(), conFormulario)
  } catch { /* el panel ya avisa si se cae la conexión; aquí no hace falta repetirlo */ }
}

onMounted(async () => {
  await cargar(true)
  abierto.value = (form.value?.sources?.length ?? 0) > 0 || activa.value
  temporizador = setInterval(() => cargar(false), 3000)
})
onUnmounted(() => clearInterval(temporizador))

const activa = computed(() => run.value && run.value.state !== 'idle')
const faltaYtDlp = computed(() =>
  !tools.value.yt_dlp && (form.value?.sources ?? []).some((s) => !/\.(m3u8|flv|ts)(\?|$)|^(rtmps?|srt|rtsp|udp|tcp):/i.test(s.url)))

const chipEstado = computed(() => {
  switch (run.value?.state) {
    case 'reels': return { tono: 'trabajando', texto: t('fuente.estado_reels') }
    case 'waiting': return { tono: 'trabajando', texto: t('fuente.estado_esperando') }
    case 'live':
      if (run.value.awaiting_audio) return { tono: 'trabajando', texto: t('fuente.estado_esperando_audio') }
      return { tono: 'emitiendo', texto: t('fuente.estado_al_aire', { nombre: nombreActual.value }) }
    case 'switching': return { tono: 'atencion', texto: t('fuente.estado_cambiando') }
    case 'stopping': return { tono: 'trabajando', texto: t('fuente.estado_deteniendo') }
    default: return { tono: 'neutro', texto: t('fuente.estado_parada') }
  }
})
const nombreActual = computed(() => {
  const s = run.value?.sources?.[run.value.current]
  return s ? (s.name || s.url) : ''
})

const TONO_FUENTE = { live: 'emitiendo', offline: 'neutro', ended: 'neutro', error: 'fallo', unknown: 'neutro' }
const estadoFuente = (i) => run.value?.sources?.[i]

function marcar() { cambios.value = true }
function anadir() {
  form.value.sources.push({ name: '', url: '' })
  marcar()
}
function quitar(i) {
  form.value.sources.splice(i, 1)
  marcar()
}
function mover(i, d) {
  const j = i + d
  const l = form.value.sources
  if (j < 0 || j >= l.length) return
  ;[l[i], l[j]] = [l[j], l[i]]
  marcar()
}

async function guardar() {
  guardando.value = true
  try {
    // El :min del campo es solo una pista del navegador: con reels se exige ≥ 1 aquí también.
    if (form.value.reels_enabled && !(form.value.wait_minutes >= 1)) form.value.wait_minutes = 1
    const limpio = { ...form.value, sources: form.value.sources.filter((s) => s.url.trim() || s.name.trim()) }
    aplicarRespuesta(await api.guardarFuenteURL(limpio), true)
    $q.notify({ type: 'positive', message: t('fuente.guardada') })
    return true
  } catch (e) {
    $q.notify({ type: 'negative', message: e instanceof ApiError ? e.message : t('fuente.error_guardar') })
    return false
  } finally {
    guardando.value = false
  }
}

async function iniciar() {
  // Arrancar con cambios sin guardar arrancaría con la lista vieja: se guarda antes.
  if (cambios.value && !(await guardar())) return
  accion.value = true
  try {
    aplicarRespuesta(await api.iniciarFuenteURL(), false)
  } catch (e) {
    $q.notify({ type: 'negative', message: e instanceof ApiError ? e.message : t('fuente.error_iniciar') })
  } finally {
    accion.value = false
  }
}

function detener() {
  $q.dialog({
    title: t('fuente.detener_titulo'),
    message: t('fuente.detener_mensaje'),
    cancel: { label: t('comun.cancelar'), flat: true, noCaps: true },
    ok: { label: t('fuente.detener_boton'), color: 'negative', unelevated: true, noCaps: true },
    persistent: true,
  }).onOk(async () => {
    accion.value = true
    try {
      aplicarRespuesta(await api.detenerFuenteURL(), false)
    } catch (e) {
      $q.notify({ type: 'negative', message: e instanceof ApiError ? e.message : t('fuente.error_detener') })
    } finally {
      accion.value = false
    }
  })
}
</script>

<template>
  <q-card v-if="form" flat bordered class="q-mb-md">
    <div class="cabecera-tarjeta row items-center no-wrap q-gutter-x-sm">
      <q-icon :name="iVincular" size="20px" aria-hidden="true" />
      <span class="ss-t-16 titulo-texto col">{{ t('fuente.titulo') }}</span>
      <ChipEstado tam="sm" :tono="chipEstado.tono" :texto="chipEstado.texto" />
      <q-btn flat dense round :icon="abierto ? iPlegar : iDesplegarSeccion"
             :aria-label="abierto ? t('fuente.plegar') : t('fuente.desplegar')" @click="abierto = !abierto" />
    </div>

    <q-card-section v-show="abierto" class="q-gutter-y-md">
      <div class="ss-t-14 ss-muted">{{ t('fuente.explicacion') }}</div>

      <q-banner v-if="!tools.ffmpeg || faltaYtDlp" dense rounded class="aviso-herramientas">
        <template #avatar><q-icon :name="iAviso" /></template>
        <span v-if="!tools.ffmpeg">{{ t('fuente.falta_ffmpeg') }}</span>
        <span v-else>{{ t('fuente.falta_ytdlp') }}</span>
      </q-banner>

      <q-banner v-if="run?.blocked_until" dense rounded class="aviso-herramientas" role="status">
        <template #avatar><q-icon :name="iAviso" /></template>
        {{ t('fuente.youtube_bloqueo', { hora: formatearFecha(run.blocked_until, { timeStyle: 'short' }) }) }}
        <template v-if="tools.youtube_cookies"> {{ t('fuente.youtube_bloqueo_cookies') }}</template>
      </q-banner>

      <q-banner v-if="tools.youtube_cookies_rejected" dense rounded class="aviso-herramientas" role="status">
        <template #avatar><q-icon :name="iAviso" /></template>
        {{ t('fuente.youtube_cookies_rechazadas') }}
      </q-banner>

      <div v-if="run?.state === 'waiting' && run.wait_until" class="ss-t-14">
        {{ t('fuente.esperando_hasta', { hora: formatearFecha(run.wait_until, { timeStyle: 'short' }) }) }}
      </div>
      <div v-if="run?.reel" class="ss-t-14 row items-center q-gutter-x-sm">
        <ChipEstado tam="sm" tono="trabajando" :texto="t('fuente.chip_reels')" />
        <span class="ellipsis col">{{ run.reel }}</span>
      </div>
      <div v-if="run?.awaiting_audio" class="ss-t-14">{{ t('fuente.directo_esperando_audio') }}</div>
      <div v-if="activa && run.switches" class="ss-t-14 ss-muted">
        {{ t('fuente.cambios', { n: run.switches }) }}
      </div>

      <!-- La lista: el orden es la prioridad. -->
      <div class="column q-gutter-y-sm">
        <div v-for="(s, i) in form.sources" :key="i" class="fila-fuente row items-start no-wrap q-gutter-x-sm">
          <div class="prioridad ss-t-14 ss-muted ss-tabular">{{ i + 1 }}</div>
          <div class="col row q-col-gutter-sm">
            <div class="col-12 col-sm-4">
              <q-input v-model="s.name" outlined dense maxlength="80" :disable="activa"
                       :label="i === 0 ? t('fuente.nombre_principal') : t('fuente.nombre_respaldo')" @update:model-value="marcar" />
            </div>
            <div class="col-12 col-sm-8">
              <q-input v-model="s.url" outlined dense :disable="activa" :label="t('fuente.url')"
                       placeholder="https://www.youtube.com/@canal/live" @update:model-value="marcar" />
            </div>
            <div v-if="estadoFuente(i)" class="col-12 row items-center q-gutter-x-sm estado-fuente">
              <ChipEstado tam="sm" :tono="estadoFuente(i).on_air && !run.awaiting_audio ? 'emitiendo' : TONO_FUENTE[estadoFuente(i).status]"
                          :texto="estadoFuente(i).on_air && !run.awaiting_audio ? t('fuente.al_aire') : t(`fuente.s_${estadoFuente(i).status}`)" />
              <span v-if="estadoFuente(i).title" class="ss-t-12 ss-muted ellipsis col">{{ estadoFuente(i).title }}</span>
              <span v-if="estadoFuente(i).last_error" class="ss-t-12 texto-error ellipsis col" :title="estadoFuente(i).last_error">
                {{ estadoFuente(i).last_error }}
              </span>
            </div>
          </div>
          <div class="column botones-fila">
            <q-btn flat dense round size="sm" :icon="iPlegar" :disable="activa || i === 0"
                   :aria-label="t('fuente.subir')" @click="mover(i, -1)" />
            <q-btn flat dense round size="sm" :icon="iDesplegarSeccion" :disable="activa || i === form.sources.length - 1"
                   :aria-label="t('fuente.bajar')" @click="mover(i, 1)" />
          </div>
          <q-btn flat dense round size="sm" :icon="iBorrar" :disable="activa" :aria-label="t('fuente.quitar')" @click="quitar(i)" />
        </div>
        <div>
          <q-btn outline no-caps size="md" :icon="iMas" :label="t('fuente.anadir')" :disable="activa || form.sources.length >= 8"
                 @click="anadir" />
        </div>
      </div>

      <q-expansion-item dense dense-toggle switch-toggle-side :icon="iAjustes" :label="t('fuente.ajustes')" header-class="ss-t-14">
        <div class="row q-col-gutter-sm q-pt-sm">
          <div class="col-6 col-sm-4">
            <q-input v-model.number="form.wait_minutes" type="number" outlined dense :min="conReels ? 1 : 0" max="1440"
                     :label="t('fuente.espera_inicio')" :hint="t('fuente.espera_inicio_ayuda')" @update:model-value="marcar" />
          </div>
          <div class="col-6 col-sm-4">
            <q-input v-model.number="form.stall_seconds" type="number" outlined dense min="3" max="300"
                     :label="t('fuente.congelamiento')" :hint="t('fuente.congelamiento_ayuda')" @update:model-value="marcar" />
          </div>
          <div class="col-6 col-sm-4">
            <q-input v-model.number="form.end_grace_seconds" type="number" outlined dense min="10" max="86400"
                     :label="t('fuente.gracia')" :hint="t('fuente.gracia_ayuda')" @update:model-value="marcar" />
          </div>
          <div class="col-6 col-sm-4">
            <q-input v-model.number="form.poll_seconds" type="number" outlined dense min="5" max="600"
                     :label="t('fuente.consulta')" @update:model-value="marcar" />
          </div>
          <div class="col-6 col-sm-4">
            <q-select v-model="form.max_height" :options="ALTURAS" outlined dense :label="t('fuente.resolucion')"
                      :option-label="(h) => `${h}p`" @update:model-value="marcar" />
          </div>
          <div class="col-12 col-sm-4 row items-center">
            <q-toggle v-model="form.return_to_primary" :label="t('fuente.regresar')" @update:model-value="marcar" />
          </div>
        </div>
        <!-- Recodificar: lo que hacía OBS. Copiar hereda los fotogramas clave y el bitrate de la fuente. -->
        <div class="row q-col-gutter-sm q-pt-md items-start">
          <div class="col-12">
            <q-toggle :model-value="recodifica" :disable="conReels" :label="t('fuente.recodificar')"
                      @update:model-value="(v) => { form.transcode = v; marcar() }" />
            <div v-if="conReels" class="ss-t-12 ss-muted q-pl-sm">{{ t('fuente.recodificar_obligatorio') }}</div>
            <div class="ss-t-12 ss-muted q-pl-sm">
              {{ recodifica ? t('fuente.recodificar_si', { encoder: tools.encoder || '—' }) : t('fuente.recodificar_no') }}
            </div>
          </div>
          <template v-if="recodifica">
            <div class="col-6 col-sm-4">
              <q-input v-model.number="form.video_kbps" type="number" outlined dense min="0" max="51000"
                       :label="t('fuente.video_kbps')"
                       :hint="t('fuente.video_kbps_ayuda', { kbps: tools.auto_video_kbps })" @update:model-value="marcar" />
            </div>
            <div class="col-6 col-sm-4">
              <q-select v-model="form.keyframe_seconds" :options="[1, 2, 3, 4]" outlined dense
                        :label="t('fuente.keyframe')" :option-label="(s) => `${s} s`" @update:model-value="marcar" />
            </div>
          </template>
        </div>

        <!-- Reels de espera: mientras el directo no tenga audio se emiten videos de la carpeta. -->
        <div class="row q-col-gutter-sm q-pt-md items-start">
          <div class="col-12">
            <q-toggle :model-value="form.reels_enabled" :label="t('fuente.reels_activar')"
                      @update:model-value="(v) => { form.reels_enabled = v; alternarReels(v) }" />
            <div class="ss-t-12 ss-muted q-pl-sm">
              {{ t('fuente.reels_carpeta') }}: <code>{{ tools.reels_dir || '—' }}</code> ·
              {{ t('fuente.reels_videos', { n: tools.reels_count ?? 0 }) }}
            </div>
            <div v-if="conReels && !tools.reels_count" class="ss-t-12 texto-error q-pl-sm">{{ t('fuente.reels_vacia') }}</div>
          </div>
          <div class="col-6 col-sm-4">
            <q-input v-model.number="form.audio_threshold_db" type="number" outlined dense min="-90" max="-10"
                     :label="t('fuente.audio_umbral')" :hint="t('fuente.audio_umbral_ayuda')" @update:model-value="marcar" />
          </div>
          <div class="col-6 col-sm-4">
            <q-input v-model="duracionTxt" type="number" outlined dense min="0.5" max="10" step="0.5"
                     :label="t('fuente.audio_duracion')" :hint="t('fuente.audio_duracion_ayuda')"
                     @blur="aplicarDuracion" @keyup.enter="aplicarDuracion" />
          </div>
          <div class="col-6 col-sm-4">
            <q-input v-model.number="form.audio_max_wait_minutes" type="number" outlined dense min="0" max="60"
                     :label="t('fuente.audio_max_espera')" :hint="t('fuente.audio_max_espera_ayuda')" @update:model-value="marcar" />
          </div>
        </div>
      </q-expansion-item>

      <div class="row items-center q-gutter-sm">
        <q-space />
        <q-btn v-if="!activa" outline no-caps :loading="guardando" :disable="!cambios" :label="t('fuente.guardar')" @click="guardar" />
        <q-btn v-if="!activa" unelevated no-caps color="primary" :icon="iAlAire" :loading="accion"
               :disable="!form.sources.some((s) => s.url.trim()) || !tools.ffmpeg" :label="t('fuente.iniciar')" @click="iniciar" />
        <q-btn v-else unelevated no-caps color="negative" :icon="iTerminar" :loading="accion"
               :label="t('fuente.detener_boton')" @click="detener" />
      </div>
    </q-card-section>
  </q-card>
</template>

<style scoped>
/* Patrón de cabecera de tarjeta (spec v1.1 §3.3), repetido a propósito en cada componente. */
.cabecera-tarjeta {
  padding: var(--ss-space-3) var(--ss-space-4);
  border-bottom: 1px solid var(--ss-border);
}
.titulo-texto { font-weight: 600; }
.prioridad { width: 1.5em; padding-top: 10px; text-align: right; flex: none; }
.botones-fila { flex: none; }
.estado-fuente { min-width: 0; }
.texto-error { color: var(--ss-danger-fg); }
.aviso-herramientas { border: 1px solid var(--ss-warn); color: var(--ss-fg); background: var(--ss-surface-2); }
</style>
