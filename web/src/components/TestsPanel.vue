<script setup lang="ts">
import { computed, ref } from 'vue'
import { api, type JobRun, type TestCase, type TestJob, type Verdict } from '../api.ts'
import { blocked } from '../access.ts'
import { testAgain } from '../actions.ts'
import { useEnv } from '../env.ts'
import { exact, sentence } from '../format.ts'
import { useResource } from '../ui.ts'
import AppIcon from './AppIcon.vue'
import AppPanel from './AppPanel.vue'
import ReportFiles from './ReportFiles.vue'
import StateMark from './StateMark.vue'
import TestCaseRow from './TestCaseRow.vue'

const { tests } = defineProps<{ tests: Verdict }>()
const { env, refresh } = useEnv()
const reason = computed(() => blocked('run-job', env.value))
const final = computed(() => tests.state === 'passed' || tests.state === 'failed')
const judged = computed(() => final.value && tests.counts.total > 0)

/** The verdict names its runs. Their logs and reports are in the list of runs. */
const runs = useResource(() => api.jobs(env.value.name), { key: () => [env.value.id, ...tests.jobs.flatMap((j) => j.runs)].join() })
const runOf = (id: string) => runs.data.value?.find((r) => r.id === id)
const runsOf = (j: TestJob) => j.runs.flatMap((id) => runOf(id) ?? [])
const which = (j: TestJob, i: number) => (j.runs.length < 2 ? 'Run' : i ? 'Second run' : 'First run')
const logOf = (r: Pick<JobRun, 'component' | 'log_ref'>) => ({ name: 'logs', params: { env: env.value.name }, query: { component: r.component, instance: r.log_ref } })

/** The mark beside it says "Running" already. */
const summary = computed(() => (tests.state === 'running' ? tests.summary.replace(/^Running /, '') : tests.summary))
const counts = computed(() => {
  const n = tests.counts
  return ([
    [n.passed, 'passed'], [n.skipped, 'skipped'], [tests.compared_with_main ? n.new : 0, 'new here'], [n.missing, 'on main, but missing here'],
  ] as const).filter(([count]) => count)
})
const only = (j: TestJob, result: TestCase['result']) => j.cases.filter((c) => c.result === result)
/** These do not fail the verdict, so they wait behind a line. */
const quieter = (j: TestJob) => ([['flaky', 'flaky: failed once and passed once'], ['already_broken', 'already broken on main']] as const)
  .map(([result, label]) => ({ result, label, count: j.counts[result], cases: only(j, result) })).filter((g) => g.cases.length)

const first = 10
const all = ref(new Set<string>())
const brokenShown = (j: TestJob) => (all.value.has(j.job) ? only(j, 'broken') : only(j, 'broken').slice(0, first))
</script>

<template>
  <AppPanel title="Tests" :hint="judged && tests.compared_with_main ? 'Compared with main' : undefined">
    <template #head><p v-if="reason && env.role !== 'reader'" id="tests-why" class="hint">{{ reason }}</p></template>
    <template v-if="env.role !== 'reader'" #actions><button type="button" class="outline-button" :disabled="!!reason" aria-describedby="tests-why" @click="testAgain(env.name, refresh)"><AppIcon name="refresh" small />Run again<span class="sr-only">, all tests</span></button></template>
    <div class="divided text-ui">
      <div class="space-y-1 px-3.5 py-3">
        <p role="status" class="flex flex-wrap items-baseline gap-x-3 gap-y-1"><StateMark :state="tests.state" /><span class="min-w-0 wrap-anywhere">{{ sentence(summary) }}</span></p>
        <ul v-if="judged && counts.length" class="quiet flex flex-wrap gap-x-4 text-xs"><li v-for="[count, label] in counts" :key="label"><span class="tabular-nums">{{ count }}</span> {{ label }}</li></ul>
        <p v-if="judged && !tests.compared_with_main" class="hint">Bento has no results of main yet. A test that fails there as well counts as broken here.</p>
      </div>
      <section v-for="j in tests.jobs" :key="j.job" :aria-label="`Tests of ${j.job}`">
        <div class="flex flex-wrap items-center gap-x-3 gap-y-1 px-3.5 py-2">
          <h3 class="font-medium wrap-anywhere">{{ j.job }}</h3>
          <StateMark :state="j.state" />
          <div class="-mr-1.5 ml-auto flex flex-wrap items-center">
            <RouterLink v-if="j.state === 'running'" class="quiet-button" :to="logOf({ component: j.job })">Follow log<span class="sr-only"> of {{ j.job }}</span></RouterLink>
            <template v-for="(r, i) in runsOf(j)" :key="r.id">
              <span class="hint ml-2" :title="exact(r.started_at)">{{ which(j, i) }}</span>
              <RouterLink v-if="r.log_ref" class="quiet-button" :to="logOf(r)">Log<span class="sr-only"> of {{ j.job }}, {{ which(j, i) }}</span></RouterLink>
              <RouterLink v-if="r.report_ref" class="quiet-button" :to="{ name: 'report', params: { env: env.name, run: r.id } }">Report<span class="sr-only"> of {{ j.job }}, {{ which(j, i) }}</span></RouterLink>
            </template>
          </div>
          <p v-if="j.reason && !tests.summary.includes(j.reason)" class="w-full wrap-anywhere" :class="j.state === 'could_not_run' ? 'text-bad-ink' : 'hint'">{{ sentence(j.reason) }}</p>
        </div>
        <ul v-if="only(j, 'broken').length" class="divided border-t border-zinc-200 dark:border-zinc-700/70" :aria-label="`Broken tests of ${j.job}`">
          <TestCaseRow v-for="c in brokenShown(j)" :key="`${c.class} ${c.name}`" :test="c" :run="runOf(c.run)" />
          <li v-if="only(j, 'broken').length > brokenShown(j).length" class="px-2 py-1.5"><button type="button" class="quiet-button" @click="all.add(j.job)">Show {{ only(j, 'broken').length - first }} more broken tests</button></li>
        </ul>
        <details v-for="g in quieter(j)" :key="g.result" class="group border-t border-zinc-200 dark:border-zinc-700/70">
          <summary class="focus-ring flex min-h-9 list-none items-center gap-1.5 px-3.5 py-1.5 -outline-offset-2 hover:bg-zinc-50 dark:hover:bg-zinc-800/60 pointer-coarse:min-h-10 [&::-webkit-details-marker]:hidden"><AppIcon name="down" small class="-rotate-90 transition-[rotate] duration-150 ease-out group-open:rotate-0" />{{ g.count }} {{ g.label }}</summary>
          <ul class="divided border-t border-zinc-200 dark:border-zinc-700/70"><TestCaseRow v-for="c in g.cases" :key="`${c.class} ${c.name}`" :test="c" :run="runOf(c.run)" /></ul>
        </details>
        <p v-if="j.more_cases" class="hint border-t border-zinc-200 px-3.5 py-2 dark:border-zinc-700/70">The report has {{ j.more_cases }} more of these.</p>
        <div v-if="j.files.length" class="space-y-1.5 border-t border-zinc-200 px-3.5 py-2.5 dark:border-zinc-700/70">
          <h4 class="label">Other files in the report</h4>
          <ReportFiles :files="j.files" :runs="j.runs" :of="`the job ${j.job}`" />
          <p v-if="j.more_files" class="hint">The report has {{ j.more_files }} more.</p>
        </div>
      </section>
    </div>
  </AppPanel>
</template>
