<script setup lang="ts">
import { computed, nextTick, onUnmounted, ref, shallowRef, useTemplateRef, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { api, type ApiError, type LogInstance } from '../api.ts'
import { useEnv } from '../env.ts'
import { ago, clockTime, exact } from '../format.ts'
import { appendPage, emptyLog, matches, type LogRow } from '../logs.ts'
import { asApiError, now, useResource } from '../ui.ts'
import AppIcon from '../components/AppIcon.vue'
import EmptyState from '../components/EmptyState.vue'
import ErrorNotice from '../components/ErrorNotice.vue'

const { env } = useEnv()
const route = useRoute()
const router = useRouter()
const text = (v: unknown) => (typeof v === 'string' ? v : '')

const names = computed(() => Object.keys(env.value.components).sort())
const component = computed({
  get: () => text(route.query.component) || env.value.problem?.component || (names.value.includes('api') ? 'api' : names.value[0] ?? ''),
  set: (component) => void router.replace({ query: { component } }),
})
/** Empty means the current instance, which can be followed. */
const instance = computed({
  get: () => text(route.query.instance),
  set: (instance) => void router.replace({ query: { component: component.value, instance: instance || undefined } }),
})
const instances = useResource(() => api.logInstances(env.value.name, component.value), { key: () => [env.value.id, component.value].join() })
const chosen = computed(() => (instances.data.value ?? []).find((i) => i.id === instance.value))
const label = (i: LogInstance) => `Revision ${i.revision}, ${ago(i.started_at, now.value)}${i.ended_at ? '' : ', running'}`

const log = shallowRef(emptyLog)
const error = shallowRef<ApiError>()
const loaded = ref(false)
const follow = ref(true)
const filter = ref('')
const errorsOnly = ref(false)
const pane = useTemplateRef('pane')
const atEnd = ref(true)
const rows = computed(() => log.value.rows.filter((r) => matches(r, filter.value, errorsOnly.value ? 'stderr' : '')))

let run = 0
let timer: ReturnType<typeof setTimeout> | undefined
async function read(mine: number) {
  if (!document.hidden || !loaded.value) {
    try {
      const last = log.value.rows.at(-1)
      const page = await api.logs(env.value.name, {
        component: component.value, instance: instance.value || undefined,
        ...(last ? { since: last.at, tail: 5000 } : { tail: 500 }),
      })
      if (mine !== run) return
      log.value = appendPage(log.value, page)
      error.value = undefined
    } catch (e) {
      if (mine !== run) return
      error.value = asApiError(e)
      if (error.value.status === 401) return
    }
    loaded.value = true
    if (atEnd.value) void nextTick(toEnd)
  }
  if (follow.value && (!instance.value || (chosen.value && !chosen.value.ended_at))) timer = setTimeout(() => void read(mine), 2000)
}
function restart(clear: boolean) {
  clearTimeout(timer)
  if (clear) {
    log.value = emptyLog
    loaded.value = false
    atEnd.value = true
  }
  void read(++run)
}
watch(() => [env.value.id, component.value, instance.value].join(), () => restart(true), { immediate: true })
watch(follow, (on) => { if (on) restart(false); else { run++; clearTimeout(timer) } })
// A new container of the followed component belongs in the picker.
watch(() => log.value.instance?.id, (id) => { if (id && instances.data.value && !instances.data.value.some((i) => i.id === id)) void instances.refresh() })
onUnmounted(() => { run++; clearTimeout(timer) })

function toEnd() { const p = pane.value; if (p) p.scrollTop = p.scrollHeight }
function onScroll() { const p = pane.value!; atEnd.value = p.scrollHeight - p.scrollTop - p.clientHeight < 40 }
const startsInstance = (r: LogRow, i: number) => i > 0 && rows.value[i - 1]!.instance !== r.instance

function download() {
  const blob = new Blob([rows.value.map((r) => `${r.at} ${r.stream} ${r.text}\n`).join('')], { type: 'text/plain' })
  const a = document.createElement('a')
  a.href = URL.createObjectURL(blob)
  a.download = `${env.value.name}-${component.value}-${log.value.instance?.id ?? 'log'}.txt`
  a.click()
  setTimeout(() => URL.revokeObjectURL(a.href), 1000)
}
</script>

<template>
  <div class="box">
    <section class="cell controls">
      <h2 class="sr-only">Logs</h2>
      <div class="field"><label for="component">Component</label>
        <select id="component" v-model="component" class="input"><option v-for="n in names" :key="n">{{ n }}</option></select></div>
      <div class="field"><label for="instance">Container</label>
        <select id="instance" v-model="instance" class="input">
          <option value="">Current</option>
          <option v-for="i in instances.data.value" :key="i.id" :value="i.id">{{ label(i) }}</option>
        </select></div>
      <div class="field grow"><label for="filter">Filter</label>
        <input id="filter" v-model="filter" type="search" class="input" autocomplete="off" spellcheck="false" placeholder="Text in a line" /></div>
      <label class="check"><input v-model="errorsOnly" type="checkbox" />Only stderr</label>
      <label class="check"><input v-model="follow" type="checkbox" :disabled="!!chosen?.ended_at" />Follow</label>
      <button type="button" class="btn" :disabled="!rows.length" @click="download"><AppIcon name="download" />Download</button>
    </section>
    <section class="cell flush">
      <div class="cell-head">
        <p v-if="log.instance" class="secondary small">
          Container <code>{{ log.instance.id }}</code> on {{ log.instance.host }}, revision {{ log.instance.revision }}, started <span :title="exact(log.instance.started_at)">{{ ago(log.instance.started_at, now) }}</span><template v-if="log.instance.ended_at">, ended <span :title="exact(log.instance.ended_at)">{{ ago(log.instance.ended_at, now) }}</span></template>
        </p>
        <p v-if="log.dropped" class="secondary small">Showing the newest {{ log.rows.length }} lines</p>
      </div>
      <div v-if="error" class="inset"><ErrorNotice :error="error" :retry="() => restart(false)" /></div>
      <p v-if="!loaded" class="inset secondary" role="status">Loading the log…</p>
      <EmptyState v-else-if="!log.rows.length && !error" :title="`${component} has written nothing yet`">New lines appear here by themselves while Follow is on.</EmptyState>
      <EmptyState v-else-if="!rows.length && !error" title="No line matches">
        {{ log.rows.length }} lines are hidden by the filter.
        <template #action><button type="button" class="btn" @click="filter = ''; errorsOnly = false">Clear the filter</button></template>
      </EmptyState>
      <div v-show="rows.length" ref="pane" class="pane" tabindex="0" role="region" :aria-label="`Log of ${component}`" @scroll.passive="onScroll">
        <template v-for="(r, i) in rows" :key="i">
          <p v-if="startsInstance(r, i)" class="cut">New container <code>{{ r.instance }}</code></p>
          <div class="line" :class="r.stream"><time :datetime="r.at" :title="r.at">{{ clockTime(r.at) }}</time><span class="stream">{{ r.stream === 'stderr' ? 'err' : '' }}</span><span class="text">{{ r.text }}</span></div>
        </template>
      </div>
      <button v-if="!atEnd && rows.length" type="button" class="btn newest" @click="toEnd"><AppIcon name="down" />Newest lines</button>
    </section>
  </div>
</template>

<style scoped>
.controls { display: flex; flex-wrap: wrap; align-items: end; gap: 0.6rem 1rem; }
.field { min-width: 10rem; }
.grow { flex: 1 1 12rem; max-width: 24rem; }
.check { min-height: var(--control); align-items: center; }
.inset { padding: 0.5rem 1rem 1rem; }
.flush { position: relative; }
.pane { height: max(18rem, 100dvh - 24rem); overflow: auto; overscroll-behavior: contain; padding: 0.5rem 0; background: var(--color-bg-sunken); font: 400 0.8125rem / 1.5 var(--font-code); }
.pane:focus-visible { outline-offset: -2px; }
.line { display: grid; grid-template-columns: 4.6rem 2rem minmax(0, 1fr); padding: 0 1rem; content-visibility: auto; contain-intrinsic-height: auto 1.22rem; }
.line time { color: var(--color-text-tertiary); }
.stream { color: var(--color-warn-text); font-weight: 650; }
.text { white-space: pre-wrap; overflow-wrap: anywhere; }
.cut { margin: 0.5rem 1rem; padding: 0.25rem 0; border-block: 1px solid var(--color-separator); color: var(--color-text-secondary); }
.newest { position: absolute; bottom: 1rem; inset-inline-end: 1.5rem; box-shadow: var(--shadow-raised); }
@media (max-width: 40rem) {
  .field { flex: 1 1 8rem; min-width: 0; }
  .grow { flex-basis: 100%; max-width: none; }
  .line { display: block; padding: 0 0.75rem; }
  .line time, .stream:not(:empty) { margin-inline-end: 0.5rem; }
}
</style>
