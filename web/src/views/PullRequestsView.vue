<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, useTemplateRef } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { api, type PullRequest } from '../api.ts'
import { takeOut } from '../actions.ts'
import { httpUrl } from '../access.ts'
import { age, ago, exact, person, short, time } from '../format.ts'
import { applyToList, listen } from '../live.ts'
import { clash, matches, pullFilters, pullId, pullName, siblings, type PullFilter } from '../pulls.ts'
import { now, openDialog, useDebounced, useResource } from '../ui.ts'
import AppIcon from '../components/AppIcon.vue'
import EmptyState from '../components/EmptyState.vue'
import LoadState from '../components/LoadState.vue'
import MenuButton, { type MenuItem } from '../components/MenuButton.vue'
import PullDialog from '../components/PullDialog.vue'
import SegmentedControl from '../components/SegmentedControl.vue'
import StateMark from '../components/StateMark.vue'

const route = useRoute()
const router = useRouter()
// Bento reads the Git host every minute, so this follows closely behind it.
const list = useResource(api.pullRequests, { every: () => 20_000 })
// States and addresses. The list says where a pull request is, this says how that is doing.
const envs = useResource(api.environments, { every: () => 60_000 })
const reread = useDebounced(() => { void list.refresh(); void envs.refresh() }, 400)
onUnmounted(listen({
  event(ev) {
    const next = applyToList(envs.data.value ?? [], ev)
    if (envs.data.value) envs.data.value = next.list
    if (next.reread || ev.state === 'destroyed') reread()
  },
  resync: reread,
}))

const all = computed(() => list.data.value?.pull_requests ?? [])
const show = computed<PullFilter>({
  get: () => (route.query.show as PullFilter) in pullFilters ? (route.query.show as PullFilter) : 'all',
  set: (v) => void router.replace({ query: { ...route.query, show: v === 'all' ? undefined : v } }),
})
const shows = computed(() => (['all', 'mine', 'free'] as const).map((value) => ({
  value, label: { all: 'All', mine: 'Mine', free: 'Without environment' }[value],
  note: list.data.value && String(all.value.filter(pullFilters[value]).length),
})))
const search = ref('')
const shown = computed(() => all.value.filter((p) => pullFilters[show.value](p) && matches(p, search.value)))

const environment = (p: PullRequest) => envs.data.value?.find((e) => e.name === p.environment?.name)
const addresses = (p: PullRequest) => Object.entries(environment(p)?.urls ?? {}).filter(([, url]) => httpUrl(url))
function note(p: PullRequest): string {
  if (p.dismissed) return 'Taken out before'
  return p.asks ? `Asks for ${p.asks}` : ''
}

// ---- choosing ----
const ids = ref<string[]>([])
/** One that was closed meanwhile drops out, and one that the search hides stays. */
const chosen = computed(() => all.value.filter((p) => ids.value.includes(pullId(p))))
const both = computed(() => clash(chosen.value))
const rest = computed(() => (chosen.value.length && !both.value ? siblings(chosen.value, all.value) : []))
const open = (pulls: PullRequest[], existing = false) => openDialog(PullDialog, { pulls, existing })
const menu = (p: PullRequest): MenuItem[] => [
  { label: 'Run it somewhere else', icon: 'box', run: () => open([p]) },
  { label: `Take out of ${p.environment!.name}`, icon: 'close', run: () => takeOut(p.environment!.name, p, reread) },
]

const searchBox = useTemplateRef('searchBox')
function slash(e: KeyboardEvent) {
  if (e.key !== '/' || e.metaKey || e.ctrlKey || (e.target as HTMLElement).closest('input:not([type=checkbox], [type=radio]), textarea, select, dialog')) return
  e.preventDefault()
  searchBox.value?.focus()
}
onMounted(() => addEventListener('keydown', slash))
onUnmounted(() => removeEventListener('keydown', slash))
</script>

<template>
  <div class="page">
    <div class="flex min-h-7 flex-wrap items-center gap-x-3 gap-y-1">
      <h1 class="page-title">Pull requests</h1>
      <p v-if="list.data.value?.read_at" class="hint ml-auto" :title="exact(list.data.value.read_at)">Read from the Git host {{ ago(list.data.value.read_at, now) }}</p>
    </div>
    <div class="flex flex-wrap items-center gap-2">
      <SegmentedControl v-model="show" label="Show" :choices="shows" />
      <div class="search-box w-full sm:w-80">
        <AppIcon name="search" small />
        <input ref="searchBox" v-model="search" type="search" aria-label="Search pull requests" autocomplete="off" spellcheck="false" placeholder="Title, number, branch or person" aria-keyshortcuts="/">
        <button v-if="search" type="button" class="icon-button size-6" aria-label="Clear" title="Clear" @click="search = ''; searchBox?.focus()"><AppIcon name="close" small /></button>
        <kbd v-else class="key pointer-coarse:hidden" aria-hidden="true">/</kbd>
      </div>
      <p class="sr-only" role="status">{{ search ? `${shown.length} found` : '' }}</p>
    </div>
    <p v-if="list.data.value?.read_at && list.data.value.unread.length" class="notice notice-warn"><AppIcon name="alert" /><span class="min-w-0 wrap-anywhere">Bento cannot read {{ list.data.value.unread.join(', ') }} at the moment. What is shown from there may be old or missing.</span></p>

    <section class="card adapt overflow-clip" aria-label="Pull requests">
      <LoadState :of="list" what="pull requests">
        <EmptyState v-if="!all.length && !list.data.value!.read_at && list.data.value!.unread.length" title="The Git host was not read yet">
          Bento reads the open pull requests every minute. They appear here by themselves.
        </EmptyState>
        <EmptyState v-else-if="!all.length" title="No open pull requests">
          The open pull requests of every repository in the catalog show up here. Choose the ones you want to try together, and Bento runs the whole platform with them.
        </EmptyState>
        <EmptyState v-else-if="!shown.length" :title="search ? `Nothing matches “${search}”` : show === 'mine' ? 'You have no open pull request' : 'Every pull request has an environment'">
          {{ search ? 'Search looks at titles, numbers, branches, components, people and environments.' : show === 'mine' ? 'Yours are found by the e-mail address of your account on the Git host.' : 'New ones show up here until somebody runs them.' }}
          <template #action><button type="button" class="outline-button" @click="search = ''; show = 'all'">Show all pull requests</button></template>
        </EmptyState>
        <table v-else class="table folds list">
          <caption class="sr-only">Open pull requests</caption>
          <thead><tr>
            <th><span class="sr-only">Choose</span></th><th>Pull request</th><th class="opt">Components</th><th>Author</th><th class="end opt">Age</th><th>Environment</th><th>Address</th><th><span class="sr-only">Actions</span></th>
          </tr></thead>
          <tbody>
            <tr v-for="p in shown" :key="pullId(p)" :class="ids.includes(pullId(p)) && 'bg-accent-50 dark:bg-accent-950/40'">
              <td class="pick-cell"><label class="-m-2 grid cursor-pointer p-2"><input v-model="ids" type="checkbox" :value="pullId(p)" class="mt-[3px] size-3.5 accent-accent-600 dark:accent-accent-400" :aria-label="`Choose ${pullName(p)}, ${p.title}`"></label></td>
              <td class="name-cell">
                <p class="wrap-anywhere">
                  <a v-if="httpUrl(p.url)" :href="p.url" target="_blank" rel="noopener" class="link whitespace-nowrap">{{ pullName(p) }}<span class="sr-only">, opens in a new tab</span></a><span v-else class="font-medium whitespace-nowrap">{{ pullName(p) }}</span>
                  {{ p.title }}
                  <span v-if="p.draft" class="tag">Draft</span>
                  <span v-if="p.build === 'failed'" class="tag bg-bad-tint text-bad-ink dark:bg-bad-tint dark:text-bad-ink">Build failed</span>
                </p>
                <p class="hint wrap-anywhere">{{ p.branch }} at <code class="code" :title="p.head">{{ short(p.head) }}</code></p>
              </td>
              <td data-label="Components" class="opt parts-cell wrap-anywhere">{{ p.components.join(', ') }}</td>
              <td data-label="Author" class="author-cell"><span :title="p.author.id">{{ person(p.author) }}</span></td>
              <td data-label="Age" class="end opt age-cell whitespace-nowrap tabular-nums" :title="`Opened ${exact(p.created_at)}`">{{ age(now - (time(p.created_at) ?? now)) }}</td>
              <td data-label="Environment" class="env-cell">
                <template v-if="p.environment">
                  <RouterLink :to="`/environments/${p.environment.name}`" class="focus-ring block rounded font-medium wrap-anywhere hover:underline">{{ p.environment.name }}</RouterLink>
                  <StateMark :state="environment(p)?.state ?? p.environment.state" class="text-xs" />
                </template>
                <template v-else><span class="quiet">None</span><p v-if="note(p)" class="hint wrap-anywhere">{{ note(p) }}</p></template>
              </td>
              <td class="address-cell" :class="{ none: !addresses(p).length }"><span class="flex flex-wrap gap-x-3">
                <a v-for="[expose, url] in addresses(p)" :key="expose" :href="url" target="_blank" rel="noopener" class="link font-normal" :title="url">{{ expose }}<span class="sr-only"> with {{ pullName(p) }}, opens in a new tab</span></a>
              </span></td>
              <td class="buttons">
                <button v-if="!p.environment" type="button" class="icon-button size-7" :aria-label="`Create an environment from ${pullName(p)}`" title="Create an environment" @click="open([p])"><AppIcon name="plus" small /></button>
                <MenuButton v-else-if="p.environment.role === 'editor'" :label="`More actions for ${pullName(p)}`" :items="menu(p)" icon-only />
              </td>
            </tr>
          </tbody>
        </table>
      </LoadState>
    </section>

    <!-- Above the sections at the bottom of a phone. -->
    <section v-if="chosen.length" class="bar fades float sticky bottom-4 z-10 mx-auto max-w-3xl space-y-2 p-3 text-ui max-md:bottom-[calc(4.25rem+env(safe-area-inset-bottom))]" aria-label="Chosen pull requests">
      <div class="flex flex-wrap items-center gap-2">
        <p class="min-w-0 flex-1 basis-56 wrap-anywhere"><span class="font-medium" role="status">{{ chosen.length }} chosen</span> <span class="quiet">{{ chosen.map(pullName).join(', ') }}</span></p>
        <button type="button" class="quiet-button" @click="ids = []">Clear</button>
        <button type="button" class="outline-button" :disabled="!!both" @click="open(chosen, true)">Add to environment</button>
        <button type="button" class="main-button-small" :disabled="!!both" @click="open(chosen)">Create environment</button>
      </div>
      <p v-if="both" class="text-xs text-warn-ink">{{ pullName(both[0]) }} and {{ pullName(both[1]) }} are of one repository. An environment runs one of them, so leave one out.</p>
      <p v-else-if="rest.length" class="flex flex-wrap items-center gap-x-2 gap-y-1 text-xs"><span class="min-w-0 wrap-anywhere">{{ rest.map(pullName).join(', ') }} {{ rest.length === 1 ? 'is' : 'are' }} on the same branch.</span><button type="button" class="outline-button" @click="ids = [...ids, ...rest.map(pullId)]">Choose {{ rest.length === 1 ? 'it' : 'them' }} too</button></p>
    </section>
  </div>
</template>

<style scoped>
@reference '../style.css';
.pick-cell { width: 2rem; }
.name-cell { min-width: 16rem; }
.parts-cell { max-width: 14rem; }
.env-cell { min-width: 8rem; max-width: 14rem; }
@container (min-width: 46rem) and (max-width: 64rem) { .opt { display: none; } }
@container (max-width: 46rem) {
  .list tr { grid-template-columns: 1.25rem repeat(2, minmax(0, 1fr)); }
  .list td.pick-cell { width: auto; }
  .list td.name-cell { grid-column: 2 / -1; min-width: 0; padding-right: 2.5rem; }
  .list td:is(.parts-cell, .env-cell) { grid-column: 2; min-width: 0; max-width: none; }
  .list td:is(.env-cell, .age-cell) { grid-row: 3; }
  .list td:is(.parts-cell, .author-cell) { grid-row: 2; }
  .list td:is(.author-cell, .age-cell) { grid-column: 3; }
  .list td.address-cell { grid-column: 2 / -1; }
}
</style>
