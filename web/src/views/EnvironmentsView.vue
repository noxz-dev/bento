<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, useTemplateRef } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { api, type BentoEvent, type Summary } from '../api.ts'
import { act, isMine } from '../actions.ts'
import { blocked, httpUrl, isInProgress, type EnvAction } from '../access.ts'
import { age, ago, bytes, exact, person, time, until } from '../format.ts'
import { applyToList, listen } from '../live.ts'
import { me } from '../session.ts'
import { now, openDialog, useDebounced, useResource } from '../ui.ts'
import AppIcon from '../components/AppIcon.vue'
import BranchTray from '../components/BranchTray.vue'
import CreateDialog from '../components/CreateDialog.vue'
import EmptyState from '../components/EmptyState.vue'
import LoadState from '../components/LoadState.vue'
import MenuButton, { type MenuItem } from '../components/MenuButton.vue'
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
const filters: Record<Show, (e: Summary) => boolean> = { all: () => true, mine: isMine, attention: needsAttention }
const shows: { value: Show; label: string }[] = [
  { value: 'all', label: 'All' }, { value: 'mine', label: 'Mine' }, { value: 'attention', label: 'Needs attention' },
]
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
  [e.name, e.state, person(e.owner), e.owner.id, e.host, ...Object.keys(e.branches), ...Object.values(e.branches)].join(' ').toLowerCase()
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
const count = (s: Show) => (list.data.value ?? []).filter(filters[s]).length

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
  ...item, blocked: blocked(action, e, me.value.identity), run: () => act(action, e, { after: reread }),
}))
const power = (e: Summary) => {
  const action = e.state === 'stopped' ? 'start' as const : 'stop' as const
  return { action, reason: blocked(action, e, me.value.identity) }
}
const create = () => openDialog(CreateDialog)
</script>

<template>
  <div class="page">
    <div class="page-head">
      <h1>Environments</h1>
      <button type="button" class="btn primary push" @click="create"><AppIcon name="plus" />Create environment</button>
    </div>
    <div class="row filters">
      <div class="segments" role="group" aria-label="Show">
        <button v-for="s in shows" :key="s.value" type="button" :aria-pressed="show === s.value" @click="show = s.value">{{ s.label }} <span class="num secondary">{{ list.data.value ? count(s.value) : '' }}</span></button>
      </div>
      <div class="search">
        <label for="search" class="sr-only">Search environments</label>
        <AppIcon name="search" />
        <input id="search" ref="searchBox" v-model="search" type="search" class="input" autocomplete="off" placeholder="Name, branch, component or owner" aria-keyshortcuts="/" />
      </div>
      <p class="sr-only" role="status">{{ search ? `${shown.length} found` : '' }}</p>
    </div>

    <div class="box adapt">
      <section class="cell flush">
        <LoadState :of="list" what="environments" :rows="6" inset>
          <EmptyState v-if="!list.data.value!.length" title="No environments yet">
            An environment runs the whole platform with your branches in it. Create one here, run <code>bento up</code> in a checkout, or put <code>[env]</code> in a pull request title.
            <template #action><button type="button" class="btn" @click="create">Create environment</button></template>
          </EmptyState>
          <EmptyState v-else-if="!shown.length" :title="search ? `Nothing matches “${search}”` : show === 'mine' ? 'You own no environment' : 'Nothing needs attention'">
            {{ search ? 'Search looks at names, branches, components, owners and hosts.' : show === 'mine' ? 'The ones you create, or that your tagged pull requests create, show up here.' : 'Failed and degraded environments show up here.' }}
            <template #action><button type="button" class="btn" @click="search = ''; show = 'all'">Show all environments</button></template>
          </EmptyState>
          <table v-else class="table folds list">
            <caption class="sr-only">Environments</caption>
            <thead>
              <tr>
                <th :aria-sort="ariaSort('state')"><button type="button" @click="sortBy('state')">State<AppIcon v-if="ariaSort('state')" :name="sort.down ? 'down' : 'up'" :size="12" /></button></th>
                <th :aria-sort="ariaSort('name')"><button type="button" @click="sortBy('name')">Name<AppIcon v-if="ariaSort('name')" :name="sort.down ? 'down' : 'up'" :size="12" /></button></th>
                <th>Branches</th>
                <th>Address</th>
                <th>Owner</th>
                <th class="opt">Host</th>
                <th class="end" :aria-sort="ariaSort('reserved_bytes')"><button type="button" @click="sortBy('reserved_bytes')">Memory<AppIcon v-if="ariaSort('reserved_bytes')" :name="sort.down ? 'down' : 'up'" :size="12" /></button></th>
                <th class="end" :aria-sort="ariaSort('created_at')"><button type="button" @click="sortBy('created_at')">Age<AppIcon v-if="ariaSort('created_at')" :name="sort.down ? 'down' : 'up'" :size="12" /></button></th>
                <th class="end opt">Expires</th>
                <th><span class="sr-only">Actions</span></th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="e in shown" :key="e.id">
                <td class="state-cell"><StateMark :state="e.state" /></td>
                <td class="name-cell whole">
                  <RouterLink :to="`/environments/${e.name}`" class="name">{{ e.name }}</RouterLink>
                  <p v-if="e.problem" class="problem wrap-any" :class="e.state === 'failed' ? 'bad' : 'warn'">{{ e.problem.message }}</p>
                  <p v-else-if="e.behind.length" class="small secondary">{{ e.behind.includes('baseline') ? 'Baseline refresh skipped' : `Behind main: ${e.behind.join(', ')}` }}</p>
                </td>
                <td class="branch-cell whole"><BranchTray :branches="e.branches" :catalog="catalog.data.value" /></td>
                <td class="address-cell"><span class="addresses">
                  <template v-for="(url, expose) in e.urls" :key="expose">
                    <a v-if="httpUrl(url)" :href="url" target="_blank" rel="noopener" class="address">{{ expose }}<AppIcon name="external" :size="12" /><span class="sr-only"> of {{ e.name }}, opens in a new tab</span></a>
                  </template>
                  <span v-if="!Object.keys(e.urls).length" class="tertiary nowrap">None</span></span>
                </td>
                <td data-label="Owner" class="owner"><span class="wrap-any" :title="e.owner.id">{{ person(e.owner) }}</span> <span v-if="e.owner.kind === 'agent'" class="tag">Agent</span></td>
                <td data-label="Host" class="opt nowrap">{{ e.host || (isInProgress(e.state) ? 'Not placed' : 'None') }}</td>
                <td data-label="Memory" class="end num">{{ e.reserved_bytes ? bytes(e.reserved_bytes) : '0' }}</td>
                <td data-label="Age" class="end num" :title="`Created ${exact(e.created_at)}, last used ${ago(e.last_used, now)}`">{{ age(now - (time(e.created_at) ?? now)) }}</td>
                <td data-label="Expires" class="end num opt" :title="e.expires_at && exact(e.expires_at)">{{ e.expires_at ? until(e.expires_at, now) : 'With its PRs' }}</td>
                <td class="buttons whole">
                  <button v-if="!power(e).reason" type="button" class="btn quiet icon" :aria-label="`${power(e).action === 'start' ? 'Start' : 'Stop'} ${e.name}`" :title="power(e).action === 'start' ? 'Start' : 'Stop'" @click="act(power(e).action, e, { after: reread })"><AppIcon :name="power(e).action === 'start' ? 'play' : 'stop'" /></button>
                  <MenuButton :label="`More actions for ${e.name}`" :items="menu(e)" icon-only />
                </td>
              </tr>
            </tbody>
          </table>
        </LoadState>
      </section>
    </div>
    <p v-if="shown.length && catalog.data.value" class="hint">Each square is a component, in the same order on every line. A filled one runs a branch, a faint one runs the baseline.</p>
  </div>
</template>

<style scoped>
.filters { gap: 0.75rem; }
.search { position: relative; flex: 1 1 14rem; max-width: 22rem; }
.search svg { position: absolute; inset-inline-start: 0.6rem; top: 50%; translate: 0 -50%; color: var(--color-text-secondary); pointer-events: none; }
.search .input { padding-inline-start: 2rem; }
.name { font-weight: 650; font-size: 0.9375rem; color: var(--color-text-primary); text-decoration-color: var(--color-border-strong); }
.name-cell { max-width: 22rem; min-width: 11rem; }
.branch-cell { max-width: 22rem; }
.problem { font-size: var(--text-small); display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical; overflow: hidden; }
.addresses { display: flex; flex-wrap: wrap; gap: 0 0.75rem; min-width: 5rem; }
.address { display: inline-flex; align-items: center; gap: 0.25rem; }
.owner { min-width: 8rem; }
.list td.buttons { white-space: nowrap; text-align: end; padding-block: 0.15rem; vertical-align: top; }
@container (min-width: 44rem) and (max-width: 66rem) { .opt { display: none; } }
@container (max-width: 44rem) {
  .list tr { position: relative; grid-template-columns: repeat(3, minmax(0, 1fr)); }
  .list td.name-cell { max-width: none; order: -3; padding-inline-end: 6rem; }
  .list td.state-cell { grid-column: 1 / -1; order: -2; }
  .list td.branch-cell { max-width: none; }
  .list td.address-cell { grid-column: 1 / -1; order: -1; }
  .list td.branch-cell { order: -1; }
  .owner { min-width: 0; }
  .list td.buttons { position: absolute; top: 0.35rem; inset-inline-end: 0.5rem; }
}
@media (max-width: 40rem) { .search { max-width: none; } }
</style>
