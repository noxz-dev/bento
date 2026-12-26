<script setup lang="ts">
import { computed, nextTick, onUnmounted, ref, useTemplateRef, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { api, type CaseResult, type ReportCase } from '../api.ts'
import { useEnv } from '../env.ts'
import { actor, ago, exact, jobDuration, sentence, short, took } from '../format.ts'
import { listen } from '../live.ts'
import {
  arrange, chunk, filterCounts, idOf, openAtFirst, pick, rangeAround, rangeAtFirst, readView, sameCase, shows, slowerRule, viewQuery,
  type Group, type Range, type Show, type Sort, type View,
} from '../testReport.ts'
import { now, useDebounced, useResource } from '../ui.ts'
import AppIcon from '../components/AppIcon.vue'
import EmptyState from '../components/EmptyState.vue'
import LoadState from '../components/LoadState.vue'
import ReportFiles from '../components/ReportFiles.vue'
import ReportRow from '../components/ReportRow.vue'
import SearchBox from '../components/SearchBox.vue'
import SegmentedControl from '../components/SegmentedControl.vue'
import StateMark from '../components/StateMark.vue'

const props = defineProps<{ run: string }>()
const { env } = useEnv()
const route = useRoute()
const router = useRouter()

const report = useResource(() => api.jobTests(env.value.name, props.run), {
  key: () => [env.value.id, props.run].join(),
  every: (t) => (t?.report === 'pending' ? 5000 : 0),
})
const reread = useDebounced(() => void report.refresh(), 300)
/** The run ends, or the first run of a verdict gets a second one. */
const unfinished = () => { const t = report.data.value; return !t || t.report === 'pending' || t.runs.length === 1 }
onUnmounted(listen({ event: (ev) => { if (ev.env === env.value.id && ev.type === 'job' && unfinished()) reread() }, resync: () => { if (unfinished()) reread() } }))

const data = computed(() => report.data.value)
const run = computed(() => data.value?.run)
const log = computed(() => run.value?.log_ref && { name: 'logs', params: { env: env.value.name }, query: { component: run.value.component, instance: run.value.log_ref } })
const runs = computed(() => (data.value && data.value.runs.length > 1 ? data.value.runs.map((id, i) => ({ id, name: i ? 'second' : 'first' })) : []))
const other = computed(() => runs.value.find((r) => r.id !== props.run))

// What is shown is in the address. Typing replaces it, everything else can be undone with Back.
const view = computed(() => readView(route.query))
const go = (part: Partial<View>, how: 'push' | 'replace' = 'push') => router[how]({ query: viewQuery({ ...view.value, ...part }) })
const text = ref(view.value.text)
let typed = text.value
const search = useDebounced(() => { typed = text.value; void go({ text: typed }, 'replace') }, 150)
watch(text, (t) => { if (t !== view.value.text) search() })
watch(() => view.value.text, (t) => { if (t !== typed) typed = text.value = t })
const show = computed({ get: () => view.value.show, set: (show) => void go({ show }) })
const sort = computed({ get: () => view.value.sort, set: (sort: Sort) => void go({ sort }) })
const narrowed = computed(() => !!view.value.text || view.value.show !== 'all')
const clear = () => { typed = text.value = ''; void go({ text: '', show: 'all' }) }

const labels: Record<Show, string> = { all: 'All', failed: 'Failed', flaky: 'Flaky', new: 'New', skipped: 'Skipped', slower: 'Slower' }
const explained: Partial<Record<Show, string>> = {
  flaky: 'Failed in one of the two runs and passed in the other.', new: 'Not in the latest check of main.', slower: slowerRule,
}
const found = computed(() => (data.value ? filterCounts(data.value) : {}))
const filters = computed(() => shows.filter((s) => found.value[s] !== undefined || s === view.value.show).map((s) => ({ value: s, label: labels[s], note: (found.value[s] ?? 0).toLocaleString('en') })))

const picked = computed(() => pick(data.value?.cases ?? [], view.value))
const groups = computed(() => arrange(picked.value, view.value.sort))

// A report can have thousands of tests. Only suites that are open have rows, and a part of them at first.
const keyOf = (g: Group) => g.name ?? ''
const first = computed(() => openAtFirst(groups.value, narrowed.value))
const touched = ref(new Map<string, boolean>())
const ranges = ref(new Map<string, Range>())
const suites = ref(chunk)
const isOpen = (g: Group) => touched.value.get(keyOf(g)) ?? first.value.has(keyOf(g))
const rangeOf = (g: Group): Range => ranges.value.get(keyOf(g)) ?? rangeAtFirst(g, groups.value, view.value)
const rows = (g: Group) => { const { from, to } = rangeOf(g); return g.cases.slice(from, to) }

/** Draws more rows and moves on to the first new one, because the button may be gone. */
async function more(e: MouseEvent, draw: () => void, before = false) {
  const button = (e.currentTarget as HTMLElement).closest('li')!
  const edge = before ? button.nextElementSibling : button.previousElementSibling
  draw()
  await nextTick()
  const next = before ? edge?.previousElementSibling : edge?.nextElementSibling
  next?.querySelector<HTMLElement>('button')?.focus()
}
const later = (g: Group) => ranges.value.set(keyOf(g), { ...rangeOf(g), to: Math.min(g.cases.length, rangeOf(g).to + 5 * chunk) })
const earlier = (g: Group) => ranges.value.set(keyOf(g), { ...rangeOf(g), from: Math.max(0, rangeOf(g).from - 5 * chunk) })

/** One test is open at a time. The row that was pressed stays under the pointer when a long one above it closes. */
async function toggle(c: ReportCase, e: MouseEvent) {
  const row = e.currentTarget as HTMLElement
  const top = row.getBoundingClientRect().top
  pressed = true
  await go({ open: sameCase(c, view.value.open) ? undefined : idOf(c) })
  await nextTick()
  scrollBy(0, row.getBoundingClientRect().top - top)
  pressed = false
}
let pressed = false

const page = useTemplateRef('page')
const missing = computed(() => !!view.value.open && data.value?.report === 'read' && !data.value.cases.some((c) => sameCase(c, view.value.open)))
/** Draws the test of the address, whatever suite it is in. */
function uncover() {
  const g = view.value.open && groups.value.find((g) => g.cases.some((c) => sameCase(c, view.value.open)))
  if (!g) return
  const at = g.cases.findIndex((c) => sameCase(c, view.value.open))
  const { from, to } = rangeOf(g)
  if (!isOpen(g)) touched.value.set(keyOf(g), true)
  if (at < from || at >= to) ranges.value.set(keyOf(g), rangeAround(at, g.cases.length))
  suites.value = Math.max(suites.value, groups.value.indexOf(g) + 1)
}
/** Leads somebody who came by a link to the test. */
async function reveal() {
  uncover()
  await nextTick()
  if (pressed) return
  const row = page.value?.querySelector<HTMLElement>('li > .open')
  if (!row) return
  const { top, bottom } = row.getBoundingClientRect()
  row.focus({ preventScroll: true })
  if (top < 0 || bottom > innerHeight / 2) row.scrollIntoView()
}
const arrangement = () => [props.run, view.value.show, view.value.text, view.value.sort].join('\n')
const shown = () => (data.value && view.value.open ? [props.run, view.value.open.suite, view.value.open.test].join('\n') : '')
watch(arrangement, () => { touched.value.clear(); ranges.value.clear(); suites.value = chunk; uncover() })
watch(shown, (id) => { if (id) void reveal() }, { immediate: true })

const outcomes = [['failed', 'bg-bad'], ['passed', 'bg-ok'], ['skipped', 'bg-zinc-400 dark:bg-zinc-500']] as const satisfies readonly (readonly [CaseResult, string])[]
const count = (n: number, one: string, many = `${one}s`) => `${n.toLocaleString('en')} ${n === 1 ? one : many}`
const moreOf = (left: number, step: number, what: string) => (left > step ? `Show ${step} more of ${count(left, what)}` : `Show ${left} more ${left === 1 ? what : `${what}s`}`)
/** What the exit code says and the cases do not. */
const odd = computed(() => {
  const t = data.value
  if (t?.report !== 'read') return undefined
  if (t.run.state === 'timeout') return 'The job ran out of time, so its report may lack tests.'
  if (t.run.exit_code && !t.counts.failed) return `The job exited with code ${t.run.exit_code}, but no test in its report failed. Its log may say why.`
  return undefined
})
const without = computed(() => {
  const r = run.value
  if (!r) return ''
  if (r.problem) return sentence(r.problem)
  if (r.state === 'timeout') return 'The job ran out of time.'
  if (r.state === 'cancelled') return 'The run was cancelled.'
  return `The job exited with code ${r.exit_code ?? 0}. A job leaves a report when it writes JUnit XML below /bento/report.`
})
</script>

<template>
  <EmptyState v-if="!data && report.error.value?.reason === 'not_found'" title="There is no such run here">
    It was deleted, or it belongs to another environment.
    <template #action><RouterLink class="outline-button-large" :to="{ name: 'jobs', params: { env: env.name } }">Show job runs</RouterLink></template>
  </EmptyState>
  <LoadState v-else :of="report" what="the report" v-slot="{ data: t }">
    <section ref="page" class="space-y-4" aria-labelledby="report-title">
      <header class="space-y-1.5 px-1">
        <div class="flex flex-wrap items-center gap-x-3 gap-y-2">
          <h2 id="report-title" class="text-base font-semibold wrap-anywhere">{{ t.run.component }}</h2>
          <span role="status" class="text-ui"><StateMark :state="t.run.state" /></span>
          <nav v-if="runs.length" class="inline-flex rounded-lg bg-zinc-100 p-0.5 dark:bg-zinc-950/50" aria-label="Runs of the same tests">
            <RouterLink v-for="r in runs" :key="r.id" class="run" :to="{ params: { run: r.id }, query: route.query }" :aria-current="r.id === props.run ? 'page' : undefined">{{ r.name === 'first' ? 'First run' : 'Second run' }}</RouterLink>
          </nav>
          <div class="flex items-center gap-1.5 sm:ml-auto">
            <RouterLink v-if="log" class="outline-button" :to="log">Log</RouterLink>
            <a v-if="t.run.report_ref && t.report !== 'gone'" class="outline-button" :href="api.reportUrl(env.name, t.run.id)" download><AppIcon name="download" small />Download report</a>
          </div>
        </div>
        <dl class="facts">
          <div><dt>Revision</dt><dd class="tabular-nums">{{ t.run.revision }}</dd></div>
          <div><dt>Commit</dt><dd><code class="code" :title="t.run.commit">{{ short(t.run.commit) }}</code></dd></div>
          <div><dt>Started by</dt><dd class="wrap-anywhere">{{ t.run.automatic ? 'Bento, to test the revision' : actor(t.run.actor).id }}</dd></div>
          <div><dt>Started</dt><dd :title="exact(t.run.started_at)">{{ ago(t.run.started_at, now) }}</dd></div>
          <div><dt>{{ t.report === 'pending' ? 'Runs for' : 'Took' }}</dt><dd class="tabular-nums">{{ jobDuration(t.run, now) }}</dd></div>
          <div v-if="t.run.exit_code"><dt>Exit code</dt><dd class="tabular-nums">{{ t.run.exit_code }}</dd></div>
        </dl>
      </header>

      <div v-if="t.report !== 'read'" class="card">
        <EmptyState v-if="t.report === 'pending'" :title="`${t.run.component} is still running`">
          Its report appears here by itself when the job is over.
          <template v-if="log" #action><RouterLink class="outline-button-large" :to="log">Follow its log</RouterLink></template>
        </EmptyState>
        <EmptyState v-else-if="t.report === 'none'" title="This run left no report">
          {{ without }}
          <template v-if="log" #action><RouterLink class="outline-button-large" :to="log">Read its log</RouterLink></template>
        </EmptyState>
        <EmptyState v-else-if="t.report === 'gone'" title="The report of this run was deleted">Bento deletes old reports. Run the job again to get a new one.</EmptyState>
        <template v-else>
          <EmptyState title="There is no JUnit report to read">The job left files, but none of them is a complete JUnit report. Look at them here, or download them.</EmptyState>
          <div v-if="t.files.length" class="space-y-1.5 border-t border-zinc-200 px-3.5 py-2.5 dark:border-zinc-700/70">
            <h3 class="label">Files of the run</h3>
            <ReportFiles :files="t.files.map((name) => ({ run: t.run.id, name }))" of="the run" />
          </div>
        </template>
      </div>

      <template v-else>
        <div class="card space-y-2.5 px-3.5 py-3">
          <div class="flex flex-wrap items-baseline gap-x-4 gap-y-1 text-ui">
            <p class="text-base font-semibold tabular-nums">{{ count(t.counts.total, 'test') }}</p>
            <ul class="flex flex-wrap gap-x-4 gap-y-1"><template v-for="[state] in outcomes" :key="state"><li v-if="t.counts[state]"><StateMark :state="state" :label="`${t.counts[state].toLocaleString('en')} ${state}`" class="tabular-nums" /></li></template></ul>
            <p v-if="t.seconds !== undefined" class="hint sm:ml-auto" title="Tests that run beside each other count one by one">{{ took(t.seconds) }} in all tests together</p>
          </div>
          <div v-if="t.counts.total" class="flex h-1.5 gap-0.5 overflow-hidden rounded-full" aria-hidden="true">
            <template v-for="[state, colour] in outcomes" :key="state"><i v-if="t.counts[state]" class="min-w-1" :class="colour" :style="{ flexGrow: t.counts[state] }" /></template>
          </div>
          <p class="hint">
            <template v-if="!t.main">Bento has no results of main to compare with.</template>
            <template v-else>Compared with the latest good check of main<template v-if="t.main.at">, <span :title="exact(t.main.at)">{{ ago(t.main.at, now) }}</span></template>.</template>
          </p>
        </div>

        <p v-if="odd" class="notice notice-warn"><AppIcon name="alert" /><span>{{ odd }}</span></p>
        <p v-if="t.more_cases" class="notice notice-warn"><AppIcon name="alert" /><span>{{ count(t.more_cases, 'test has', 'tests have') }} no row of their own here, because the report has too many. Download it to read all of them.</span></p>
        <p v-if="t.shortened" class="notice notice-warn"><AppIcon name="alert" /><span>The report is very large, so some tests lack their messages and files here. Download it to read all of them.</span></p>
        <p v-if="missing" class="notice" role="status"><AppIcon name="info" /><span class="wrap-anywhere">This run has no test named “{{ view.open?.test }}”.</span></p>

        <EmptyState v-if="!t.cases.length" title="The report has no tests">It is a JUnit report without a single test case.</EmptyState>
        <section v-else class="space-y-2" aria-label="Tests">
          <div class="flex flex-wrap items-center gap-x-3 gap-y-2">
            <SearchBox v-model="text" slash class="w-full sm:w-64" label="Search tests" placeholder="Search tests" />
            <SegmentedControl v-model="show" label="Show" :choices="filters" />
            <label class="flex items-center gap-2 text-xs text-zinc-600 sm:ml-auto dark:text-zinc-300">Sort by
              <select v-model="sort" class="select-field field-small w-auto"><option value="failed">Failed first</option><option value="report">Report order</option><option value="slowest">Slowest first</option></select>
            </label>
          </div>
          <p class="hint px-1"><span role="status"><template v-if="narrowed">{{ count(picked.length, 'test') }} shown. </template></span>{{ explained[view.show] }}</p>

          <div class="card">
            <EmptyState v-if="!groups.length" :title="view.text ? `No test matches “${view.text}”` : 'No test matches this filter'">
              {{ view.text && view.show !== 'all' ? `Only the filter “${labels[view.show]}” was searched.` : 'The other tests of the run are hidden.' }}
              <template #action><button type="button" class="outline-button" @click="clear">Show all tests</button></template>
            </EmptyState>
            <ul v-else class="divided text-ui">
              <li v-for="g in groups.slice(0, suites)" :key="keyOf(g)">
                <h3 v-if="g.name !== undefined" class="suite">
                  <button type="button" :aria-expanded="isOpen(g)" @click="touched.set(keyOf(g), !isOpen(g))">
                    <AppIcon name="down" small class="mt-0.75 transition-[rotate] duration-150 ease-out" :class="!isOpen(g) && '-rotate-90'" />
                    <span class="min-w-0 flex-1 basis-48 wrap-anywhere">{{ g.name || 'Without a suite' }}</span>
                    <span class="flex flex-wrap items-center gap-x-3 text-xs leading-5 font-normal tabular-nums">
                      <StateMark v-if="g.failed" state="failed" :label="`${g.failed} failed`" />
                      <span class="quiet">{{ count(g.cases.length, 'test') }}</span>
                      <span class="quiet text-right sm:min-w-12">{{ g.seconds === undefined ? '' : took(g.seconds) }}</span>
                    </span>
                  </button>
                </h3>
                <ul v-if="g.name === undefined || isOpen(g)" class="rows" :aria-label="g.name === undefined ? 'Tests, slowest first' : `Tests of ${g.name || 'no suite'}`">
                  <li v-if="rangeOf(g).from" class="px-2 py-1"><button type="button" class="quiet-button" @click="more($event, () => earlier(g), true)"><AppIcon name="up" small />Show {{ Math.min(5 * chunk, rangeOf(g).from) }} earlier tests</button></li>
                  <ReportRow v-for="c in rows(g)" :key="`${c.class}\n${c.name}`" :test="c" :run="t.run" :env="env.name" :other="other" :suite="g.name === undefined" :open="sameCase(c, view.open)" @toggle="toggle(c, $event)" />
                  <li v-if="rangeOf(g).to < g.cases.length" class="px-2 py-1"><button type="button" class="quiet-button" @click="more($event, () => later(g))"><AppIcon name="down" small />{{ moreOf(g.cases.length - rangeOf(g).to, 5 * chunk, 'test') }}</button></li>
                </ul>
              </li>
              <li v-if="suites < groups.length" class="px-2 py-1.5"><button type="button" class="quiet-button" @click="more($event, () => suites += chunk)"><AppIcon name="down" small />{{ moreOf(groups.length - suites, chunk, 'suite') }}</button></li>
            </ul>
          </div>
        </section>

        <section v-if="t.files.length" class="space-y-1.5 px-1" aria-labelledby="report-files">
          <h3 id="report-files" class="label">Other files in the report</h3>
          <ReportFiles :files="t.files.map((name) => ({ run: t.run.id, name }))" of="the run" />
          <p v-if="t.more_files" class="hint">The report has {{ t.more_files }} more. Download it to see all of them.</p>
        </section>
      </template>
    </section>
  </LoadState>
</template>

<style scoped>
@reference '../style.css';
.facts {
  @apply flex flex-wrap gap-x-5 gap-y-1 text-xs;
  & > div { @apply flex gap-1.5; }
  & dt { @apply quiet shrink-0; }
}
/* As in SegmentedControl, for links. */
.run {
  @apply focus-ring inline-flex h-7 items-center rounded-md px-2 text-xs whitespace-nowrap text-zinc-600 transition-colors duration-150 hover:text-zinc-900 aria-[current]:bg-white aria-[current]:font-medium aria-[current]:text-zinc-900 aria-[current]:shadow-sm dark:text-zinc-400 dark:hover:text-zinc-100 dark:aria-[current]:bg-zinc-700 dark:aria-[current]:text-zinc-100 pointer-coarse:h-9;
}
/* The name of a long suite stays below the header of the page while its tests go by. */
.suite {
  @apply sticky top-11 z-10 rounded-xl bg-white font-medium dark:bg-zinc-900;
  & > button { @apply focus-ring flex min-h-9 w-full flex-wrap items-start gap-x-2 gap-y-0.5 rounded-xl px-3.5 py-2 text-left hover:bg-zinc-50 focus-visible:ring-inset dark:hover:bg-zinc-800/60 pointer-coarse:min-h-10; }
}
.rows { @apply pb-1.5; }
</style>
