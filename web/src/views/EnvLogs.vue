<script setup lang="ts">
import { computed, nextTick, onUnmounted, ref, shallowRef, useTemplateRef, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { api, type ApiError, type LogInstance } from '../api.ts'
import { useEnv } from '../env.ts'
import { ago, clockTime, exact, queryText } from '../format.ts'
import { appendPage, emptyLog, matches, prependPage, type LogRow } from '../logs.ts'
import { asApiError, now, useResource, useTask } from '../ui.ts'
import AppIcon from '../components/AppIcon.vue'
import EmptyState from '../components/EmptyState.vue'
import ErrorNotice from '../components/ErrorNotice.vue'
import SearchBox from '../components/SearchBox.vue'
import ToggleSwitch from '../components/ToggleSwitch.vue'

const { env } = useEnv()
const route = useRoute()
const router = useRouter()

// Chosen once, so that the log does not change while it is read. A problem can also name a shared server.
const broken = Object.keys(env.value.components).find((n) => n === env.value.problem?.component)
const component = computed({
  get: () => queryText(route.query.component) || broken || ('api' in env.value.components ? 'api' : Object.keys(env.value.components).sort()[0] ?? ''),
  set: (component) => void router.replace({ query: { component } }),
})
/** With the gate, whose log only a link opens. */
const names = computed(() => [...new Set([...Object.keys(env.value.components), component.value])].sort())
/** Empty means the current instance, which can be followed. */
const instance = computed({
  get: () => queryText(route.query.instance),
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
  if (follow.value && (!instance.value || !log.value.instance?.ended_at)) timer = setTimeout(() => void read(mine), 2000)
}
const older = useTask()
async function readOlder() {
  const first = log.value.rows[0]!
  const key = watched()
  const page = await older.run(() => api.logs(env.value.name, { component: component.value, instance: first.instance, until: first.at, tail: 1000 }))
  if (key !== watched()) return void (older.error.value = undefined)
  if (!page) return
  const p = pane.value!
  const fromEnd = p.scrollHeight - p.scrollTop
  log.value = prependPage(log.value, page)
  await nextTick()
  p.scrollTop = p.scrollHeight - fromEnd // the line that was at the top stays there
}
const watched = () => [env.value.id, component.value, instance.value].join()
function restart(clear: boolean) {
  clearTimeout(timer)
  if (clear) {
    log.value = emptyLog
    loaded.value = false
    atEnd.value = true
    older.error.value = undefined
  }
  void read(++run)
}
watch(watched, () => restart(true), { immediate: true })
watch(follow, (on) => { if (on) restart(false); else clearTimeout(timer) })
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
  <section class="flex flex-col gap-3" aria-label="Logs">
    <div class="flex flex-wrap items-center gap-x-3 gap-y-2">
      <label class="sr-only" for="component">Component</label>
      <select id="component" v-model="component" class="select-field field-small w-auto min-w-36 max-sm:flex-1"><option v-for="n in names" :key="n">{{ n }}</option></select>
      <label class="sr-only" for="instance">Container</label>
      <select id="instance" v-model="instance" class="select-field field-small w-auto max-w-72 min-w-36 max-sm:flex-1">
        <option value="">Current container</option>
        <option v-for="i in instances.data.value" :key="i.id" :value="i.id">{{ label(i) }}</option>
      </select>
      <SearchBox v-model="filter" class="w-full sm:w-64" label="Filter lines" placeholder="Filter lines" />
      <ToggleSwitch v-model="errorsOnly">Only stderr</ToggleSwitch>
      <ToggleSwitch v-model="follow" :disabled="!!chosen?.ended_at">Follow</ToggleSwitch>
      <button type="button" class="outline-button ml-auto" :disabled="!rows.length" @click="download"><AppIcon name="download" small />Download</button>
    </div>
    <div class="card relative overflow-clip">
      <p v-if="log.instance?.id" class="hint border-b border-zinc-200 px-3.5 py-2 dark:border-zinc-700/70">
        Container <code class="code">{{ log.instance.id }}</code> on {{ log.instance.host }}, revision {{ log.instance.revision }}, started <span :title="exact(log.instance.started_at)">{{ ago(log.instance.started_at, now) }}</span><template v-if="log.instance.ended_at">, ended <span :title="exact(log.instance.ended_at)">{{ ago(log.instance.ended_at, now) }}</span></template>
      </p>
      <div v-if="error" class="p-3"><ErrorNotice :error="error" :retry="() => restart(false)" /></div>
      <div v-if="!loaded" class="grid place-content-center py-16" role="status"><div class="after-a-moment grid justify-items-center gap-3"><p class="quiet text-sm">Reading the log…</p><div class="loading-bar" aria-hidden="true" /></div></div>
      <EmptyState v-else-if="!log.rows.length && !error" :title="`${component} has written nothing yet`">New lines appear here by themselves while Follow is on.</EmptyState>
      <EmptyState v-else-if="!rows.length && !error" title="No line matches">
        {{ log.rows.length }} lines are hidden by the filter.
        <template #action><button type="button" class="outline-button" @click="filter = ''; errorsOnly = false">Clear the filter</button></template>
      </EmptyState>
      <div v-show="rows.length" ref="pane" class="pane focus-ring focus-visible:ring-inset" tabindex="0" role="region" :aria-label="`Log of ${component}`" @scroll.passive="onScroll">
        <p v-if="log.dropped" class="px-3.5 pb-1.5 font-sans"><button type="button" class="quiet-button -ml-1.5" :disabled="older.busy.value" @click="readOlder"><AppIcon name="up" small />Show older lines</button></p>
        <div v-if="older.error.value" class="px-3 pb-2 font-sans"><ErrorNotice :error="older.error.value" /></div>
        <template v-for="(r, i) in rows" :key="i">
          <p v-if="startsInstance(r, i)" class="quiet my-2 border-y border-zinc-200 px-3.5 py-1 font-sans dark:border-zinc-700/70">New container <code class="code">{{ r.instance }}</code></p>
          <div class="line" :class="r.stream === 'stderr' && 'bg-warn-tint'"><time :datetime="r.at" :title="r.at">{{ clockTime(r.at) }}</time><span class="font-medium text-warn-ink">{{ r.stream === 'stderr' ? 'err' : '' }}</span><span class="wrap-anywhere whitespace-pre-wrap">{{ r.text }}</span></div>
        </template>
      </div>
      <button v-if="!atEnd && rows.length" type="button" class="outline-button absolute right-4 bottom-4 bg-white shadow-float dark:bg-zinc-800" @click="toEnd"><AppIcon name="down" small />Newest lines</button>
    </div>
  </section>
</template>

<style scoped>
@reference '../style.css';
.pane { @apply overflow-auto overscroll-contain bg-zinc-50 py-2 font-mono text-xs leading-5 dark:bg-zinc-950/40; height: max(18rem, 100dvh - 17.5rem); }
.line { @apply grid grid-cols-[4.5rem_2rem_minmax(0,1fr)] px-3.5; }
.line > time { @apply quiet; }
@media (max-width: 40rem) {
  .line { display: block; }
  .line > :is(time, span:not(:last-child, :empty)) { margin-inline-end: 0.5rem; }
  .pane { height: max(18rem, 100dvh - 26rem); }
}
</style>
