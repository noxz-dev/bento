<script setup lang="ts">
import { computed, onUnmounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { api, type AuditFilter, type BentoEvent } from '../api.ts'
import { listen } from '../live.ts'
import { useResource, useTask } from '../ui.ts'
import EmptyState from '../components/EmptyState.vue'
import ErrorNotice from '../components/ErrorNotice.vue'
import EventRow from '../components/EventRow.vue'
import LoadState from '../components/LoadState.vue'

const route = useRoute()
const router = useRouter()
const size = 50
const types: { value: string; label: string }[] = [
  { value: '', label: 'Everything' }, { value: 'state', label: 'State changes' }, { value: 'revision', label: 'Revisions' },
  { value: 'job', label: 'Job runs' }, { value: 'action', label: 'Actions' }, { value: 'move', label: 'Moves between hosts' }, { value: 'admin', label: 'Admin work' }, { value: 'sweep', label: 'Orphan sweep' },
]
const one = (k: string) => (typeof route.query[k] === 'string' ? (route.query[k] as string) : '')
const filter = computed<AuditFilter>(() => ({ env: one('env'), actor: one('actor'), type: one('type') }))
const form = ref({ env: '', actor: '', type: '' })
watch(filter, (f) => { form.value = { env: f.env!, actor: f.actor!, type: f.type! } }, { immediate: true })
const filtered = computed(() => !!(filter.value.env || filter.value.actor || filter.value.type))

function apply() {
  const f = form.value
  void router.replace({ query: { env: f.env.trim() || undefined, actor: f.actor.trim() || undefined, type: f.type || undefined } })
}
const clear = () => void router.replace({ query: {} })

const older = ref<BentoEvent[]>([])
const end = ref(false)
const newer = ref(0)
const first = useResource(async () => {
  const read = await api.audit({ ...filter.value, limit: size })
  older.value = []
  newer.value = 0
  end.value = read.length < size
  return read
}, { key: () => JSON.stringify(filter.value) })
const all = computed(() => [...(first.data.value ?? []), ...older.value])
const more = useTask()
async function loadMore() {
  const key = JSON.stringify(filter.value)
  const read = await more.run(() => api.audit({ ...filter.value, limit: size, before: all.value.at(-1)!.seq }))
  if (!read || key !== JSON.stringify(filter.value)) return
  older.value = [...older.value, ...read]
  end.value = read.length < size
}
// New entries are counted, not inserted: the list must not move while it is read.
onUnmounted(listen({
  event(ev) {
    const f = filter.value
    if ((!f.type || f.type === ev.type) && (!f.env || f.env === ev.env_name || f.env === ev.env) && (!f.actor || ev.actor.includes(f.actor))) newer.value++
  },
  resync() { newer.value++ },
}))
</script>

<template>
  <div class="page">
    <div class="flex flex-wrap items-baseline gap-x-3 gap-y-1"><h1 class="page-title">Audit</h1><p class="hint">Who changed what, and when.</p></div>
    <form class="flex flex-wrap items-end gap-x-2 gap-y-2.5" @submit.prevent="apply">
      <div class="w-52 space-y-1 max-sm:w-full"><label for="f-env" class="label">Environment</label><input id="f-env" v-model="form.env" class="field field-small" autocomplete="off" autocapitalize="none" spellcheck="false" placeholder="checkout-v2" @change="apply"></div>
      <div class="w-64 space-y-1 max-sm:w-full"><label for="f-actor" class="label">Who</label><input id="f-actor" v-model="form.actor" class="field field-small" autocomplete="off" autocapitalize="none" spellcheck="false" placeholder="user:anna@example.com" @change="apply"></div>
      <div class="w-44 space-y-1 max-sm:w-full"><label for="f-type" class="label">What</label><select id="f-type" v-model="form.type" class="select-field field-small" @change="apply"><option v-for="t in types" :key="t.value" :value="t.value">{{ t.label }}</option></select></div>
      <button v-if="filtered" type="button" class="quiet-button mb-0.5" @click="clear">Clear filters</button>
      <button class="sr-only" tabindex="-1">Apply filters</button>
    </form>
    <section class="card adapt overflow-clip text-ui" aria-label="Entries">
      <p v-if="newer" class="border-b border-zinc-200 px-3.5 py-2 dark:border-zinc-700/70" role="status"><button type="button" class="outline-button" @click="first.refresh">{{ newer === 1 ? 'Show 1 newer entry' : `Show ${newer} newer entries` }}</button></p>
      <LoadState :of="first" what="the audit log">
        <EmptyState v-if="!all.length" :title="filtered ? 'No entry matches these filters' : 'Nothing has happened yet'">
          {{ filtered ? 'Check the spelling. People are written as user:name@example.com and agents as agent:name.' : 'Every revision, job run and action is recorded here.' }}
          <template v-if="filtered" #action><button type="button" class="outline-button" @click="clear">Clear filters</button></template>
        </EmptyState>
        <ol class="divided"><EventRow v-for="e in all" :key="e.seq" :event="e" show-env /></ol>
        <div v-if="all.length" class="space-y-2 border-t border-zinc-200 px-3.5 py-2.5 dark:border-zinc-700/70">
          <ErrorNotice v-if="more.error.value" :error="more.error.value" />
          <button v-if="!end" type="button" class="outline-button" :disabled="more.busy.value" @click="loadMore">Show older entries</button>
          <p v-else class="hint">That is everything that is stored.</p>
        </div>
      </LoadState>
    </section>
  </div>
</template>
