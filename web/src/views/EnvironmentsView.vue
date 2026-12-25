<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, useTemplateRef } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { api, type BentoEvent, type Summary } from '../api.ts'
import { act } from '../actions.ts'
import { blocked, httpUrl, isInProgress, type EnvAction } from '../access.ts'
import { age, ago, bytes, exact, person, time, until } from '../format.ts'
import { applyToList, listen } from '../live.ts'
import { now, openDialog, useDebounced, useResource } from '../ui.ts'
import AppIcon from '../components/AppIcon.vue'
import BranchTray from '../components/BranchTray.vue'
import CreateDialog from '../components/CreateDialog.vue'
import EmptyState from '../components/EmptyState.vue'
import LoadState from '../components/LoadState.vue'
import MenuButton, { type MenuItem } from '../components/MenuButton.vue'
import SegmentedControl from '../components/SegmentedControl.vue'
import StateMark from '../components/StateMark.vue'

const route = useRoute()
const router = useRouter()
const catalog = useResource(api.catalog)

// Events that arrive while the list is being read are applied to the answer again,
// because the answer may be older than they are.
let during: BentoEvent[] = []
const list = useResource(async () => {
  during = []
  const read = await api.environments()
  return during.reduce((l, ev) => applyToList(l, ev).list, read)
}, { every: () => 60_000 })
const reread = useDebounced(() => void list.refresh(), 400)
onUnmounted(listen({
  event(ev) {
    during.push(ev)
    const next = applyToList(list.data.value ?? [], ev)
    if (list.data.value) list.data.value = next.list
    if (next.reread) reread()
  },
  resync: reread,
}))

type Show = 'all' | 'mine' | 'attention'
type SortKey = 'name' | 'state' | 'reserved_bytes' | 'created_at'
const needsAttention = (e: Summary) => !!e.problem || e.state === 'failed' || e.state === 'degraded'
const filters: Record<Show, (e: Summary) => boolean> = { all: () => true, mine: (e) => e.mine, attention: needsAttention }
const show = computed<Show>({
  get: () => (route.query.show as Show) in filters ? (route.query.show as Show) : 'all',
  set: (v) => void router.replace({ query: { ...route.query, show: v === 'all' ? undefined : v } }),
})
const search = ref('')
const sort = ref<{ key: SortKey; down: boolean }>({ key: 'name', down: false })
function sortBy(key: SortKey) {
  sort.value = { key, down: sort.value.key === key ? !sort.value.down : key !== 'name' && key !== 'state' }
}
const ariaSort = (key: SortKey) => sort.value.key === key ? (sort.value.down ? 'descending' : 'ascending') : undefined

const text = (e: Summary) =>
  [e.name, e.state, person(e.creator), e.creator.id, e.host, ...Object.keys(e.branches), ...Object.values(e.branches)].join(' ').toLowerCase()
const shown = computed(() => {
  const { key, down } = sort.value
  const q = search.value.trim().toLowerCase()
  return (list.data.value ?? [])
    .filter((e) => filters[show.value](e) && text(e).includes(q))
    .sort((a, b) => {
      const [x, y] = [a[key], b[key]]
      return ((x < y ? -1 : x > y ? 1 : 0) * (down ? -1 : 1)) || a.name.localeCompare(b.name)
    })
})
const shows = computed(() => (['all', 'mine', 'attention'] as const).map((value) => ({
  value, label: { all: 'All', mine: 'Mine', attention: 'Needs attention' }[value],
  note: list.data.value && String(list.data.value.filter(filters[value]).length),
})))

const searchBox = useTemplateRef('searchBox')
function slash(e: KeyboardEvent) {
  if (e.key !== '/' || e.metaKey || e.ctrlKey || (e.target as HTMLElement).closest('input, textarea, select, dialog')) return
  e.preventDefault()
  searchBox.value?.focus()
}
onMounted(() => addEventListener('keydown', slash))
onUnmounted(() => removeEventListener('keydown', slash))

const menuActions: [EnvAction, Omit<MenuItem, 'run'>][] = [
  ['redeploy', { label: 'Redeploy all', icon: 'refresh' }],
  ['extend', { label: 'Extend lifetime', icon: 'history' }],
  ['destroy', { label: 'Destroy', icon: 'trash', danger: true }],
]
const menu = (e: Summary): MenuItem[] => menuActions.map(([action, item]) => ({
  ...item, blocked: blocked(action, e), run: () => act(action, e, { after: reread }),
}))
const power = (e: Summary) => {
  const action = e.state === 'stopped' ? 'start' as const : 'stop' as const
  return { action, reason: blocked(action, e) }
}
const create = () => openDialog(CreateDialog)
</script>

<template>
  <div class="page">
    <div class="flex flex-wrap items-center gap-x-3 gap-y-2.5">
      <h1 class="page-title">Environments</h1>
      <RouterLink to="/saved-data" class="outline-button ml-auto"><AppIcon name="data" small /><span class="max-sm:sr-only">Saved data</span></RouterLink>
      <button type="button" class="main-button-small" @click="create"><AppIcon name="plus" small />Create environment</button>
    </div>
    <div class="flex flex-wrap items-center gap-2">
      <SegmentedControl v-model="show" label="Show" :choices="shows" />
      <div class="search-box w-full sm:w-80">
        <AppIcon name="search" small />
        <input ref="searchBox" v-model="search" type="search" aria-label="Search environments" autocomplete="off" spellcheck="false" placeholder="Name, branch, component or person" aria-keyshortcuts="/">
        <button v-if="search" type="button" class="icon-button size-6" aria-label="Clear" title="Clear" @click="search = ''; searchBox?.focus()"><AppIcon name="close" small /></button>
        <kbd v-else class="key pointer-coarse:hidden" aria-hidden="true">/</kbd>
      </div>
      <p class="sr-only" role="status">{{ search ? `${shown.length} found` : '' }}</p>
    </div>

    <section class="card adapt overflow-clip" aria-label="Environments">
      <LoadState :of="list" what="environments">
        <EmptyState v-if="!list.data.value!.length" title="No environments yet">
          An environment runs the whole platform with your branches in it. Create one here, choose <RouterLink to="/pull-requests" class="link">open pull requests</RouterLink>, run <code class="code">bento up</code> in a checkout, or put <code class="code">[env]</code> in a pull request title.
          <template #action><button type="button" class="main-button" @click="create">Create environment</button></template>
        </EmptyState>
        <EmptyState v-else-if="!shown.length" :title="search ? `Nothing matches “${search}”` : show === 'mine' ? 'You have work in no environment' : 'Nothing needs attention'">
          {{ search ? 'Search looks at names, branches, components, people and hosts.' : show === 'mine' ? 'The ones you create, or that have a branch or pull request of yours, show up here.' : 'Failed and degraded environments show up here.' }}
          <template #action><button type="button" class="outline-button" @click="search = ''; show = 'all'">Show all environments</button></template>
        </EmptyState>
        <table v-else class="table folds list">
          <caption class="sr-only">Environments</caption>
          <thead>
            <tr>
              <th :aria-sort="ariaSort('state')"><button type="button" @click="sortBy('state')">State<AppIcon v-if="ariaSort('state')" :name="sort.down ? 'down' : 'up'" small /></button></th>
              <th :aria-sort="ariaSort('name')"><button type="button" @click="sortBy('name')">Name<AppIcon v-if="ariaSort('name')" :name="sort.down ? 'down' : 'up'" small /></button></th>
              <th>Branches</th>
              <th>Address</th>
              <th>Created by</th>
              <th class="opt">Host</th>
              <th class="end opt-3" :aria-sort="ariaSort('reserved_bytes')"><button type="button" @click="sortBy('reserved_bytes')">Memory<AppIcon v-if="ariaSort('reserved_bytes')" :name="sort.down ? 'down' : 'up'" small /></button></th>
              <th class="end opt-2" :aria-sort="ariaSort('created_at')"><button type="button" @click="sortBy('created_at')">Age<AppIcon v-if="ariaSort('created_at')" :name="sort.down ? 'down' : 'up'" small /></button></th>
              <th class="end opt">Expires</th>
              <th><span class="sr-only">Actions</span></th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="e in shown" :key="e.id">
              <td class="state-cell"><StateMark :state="e.state" /></td>
              <td class="name-cell whole">
                <RouterLink :to="`/environments/${e.name}`" class="focus-ring rounded font-medium wrap-anywhere hover:underline">{{ e.name }}</RouterLink>
                <p v-if="e.problem" class="line-clamp-2 text-xs wrap-anywhere" :class="e.state === 'failed' ? 'text-bad-ink' : 'text-warn-ink'" :title="e.problem.message">{{ e.problem.message }}</p>
                <p v-else-if="e.behind.length" class="hint">{{ e.behind.includes('baseline') ? 'Baseline refresh skipped' : `Behind main: ${e.behind.join(', ')}` }}</p>
              </td>
              <td class="branch-cell whole"><BranchTray :branches="e.branches" :catalog="catalog.data.value" /></td>
              <td class="address-cell" :class="{ none: !Object.keys(e.urls).length }">
                <span class="flex gap-x-3 max-lg:flex-wrap">
                  <template v-for="(url, expose) in e.urls" :key="expose">
                    <a v-if="httpUrl(url)" :href="url" target="_blank" rel="noopener" class="link font-normal" :title="url">{{ expose }}<span class="sr-only"> of {{ e.name }}, opens in a new tab</span></a>
                  </template>
                  <span v-if="!Object.keys(e.urls).length" class="quiet">None yet</span>
                </span>
              </td>
              <td data-label="Created by"><span :title="e.creator.id">{{ person(e.creator) }}</span> <span v-if="e.creator.kind === 'agent'" class="tag">Agent</span></td>
              <td data-label="Host" class="opt whitespace-nowrap" :class="!e.host && 'quiet'">{{ e.host || (isInProgress(e.state) ? 'Not placed' : 'None') }}</td>
              <td data-label="Memory" class="end opt-3 whitespace-nowrap tabular-nums" :class="!e.reserved_bytes && 'quiet'">{{ e.reserved_bytes ? bytes(e.reserved_bytes) : '0' }}</td>
              <td data-label="Age" class="end opt-2 whitespace-nowrap tabular-nums" :title="`Created ${exact(e.created_at)}, last used ${ago(e.last_used, now)}`">{{ age(now - (time(e.created_at) ?? now)) }}</td>
              <td data-label="Expires" class="end opt whitespace-nowrap tabular-nums" :title="e.expires_at && exact(e.expires_at)">{{ e.expires_at ? until(e.expires_at, now) : 'With its PRs' }}</td>
              <td class="buttons"><span class="inline-flex">
                <button v-if="!power(e).reason" type="button" class="icon-button size-7" :aria-label="`${power(e).action === 'start' ? 'Start' : 'Stop'} ${e.name}`" :title="power(e).action === 'start' ? 'Start' : 'Stop'" @click="act(power(e).action, e, { after: reread })"><AppIcon :name="power(e).action === 'start' ? 'play' : 'stop'" small /></button>
                <MenuButton v-if="e.role !== 'reader'" :label="`More actions for ${e.name}`" :items="menu(e)" icon-only />
              </span></td>
            </tr>
          </tbody>
        </table>
      </LoadState>
    </section>
    <p v-if="shown.length && catalog.data.value" class="hint px-1">Each square is a component, in the same order on every line. A green one runs a branch, a grey one runs the baseline.</p>
  </div>
</template>

<style scoped>
@reference '../style.css';
.name-cell { min-width: 11rem; max-width: 20rem; }
.branch-cell { max-width: 22rem; }
/* What gives way first while the table still fits as one. The blocks of a narrow page show it all again. */
@container (min-width: 46rem) and (max-width: 78rem) { .opt { display: none; } }
@container (min-width: 46rem) and (max-width: 66rem) {
  .opt-2 { display: none; }
  .name-cell { min-width: 9rem; max-width: 13rem; }
  .branch-cell { max-width: 14rem; }
}
@container (min-width: 46rem) and (max-width: 54rem) { .opt-3 { display: none; } }
@container (max-width: 46rem) {
  .list tr { grid-template-columns: repeat(3, minmax(0, 1fr)); }
  .list td.state-cell { grid-column: 1 / -1; order: -3; }
  .list td.name-cell { max-width: none; order: -2; }
  .list td:is(.branch-cell, .address-cell) { max-width: none; grid-column: 1 / -1; order: -1; }
}
</style>
