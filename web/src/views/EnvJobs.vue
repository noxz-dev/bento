<script setup lang="ts">
import { computed, onUnmounted } from 'vue'
import { api } from '../api.ts'
import { blocked } from '../access.ts'
import { useEnv } from '../env.ts'
import { actor, ago, exact, jobDuration, sentence, short } from '../format.ts'
import { listen } from '../live.ts'
import { now, openDialog, useDebounced, useResource } from '../ui.ts'
import AppIcon from '../components/AppIcon.vue'
import AppPanel from '../components/AppPanel.vue'
import EmptyState from '../components/EmptyState.vue'
import LoadState from '../components/LoadState.vue'
import ReportDialog from '../components/ReportDialog.vue'
import RunJobDialog from '../components/RunJobDialog.vue'
import StateMark from '../components/StateMark.vue'

const { env } = useEnv()
const runs = useResource(() => api.jobs(env.value.name), {
  key: () => env.value.id,
  every: (runs) => (runs?.some((r) => r.state === 'running') ? 3000 : 30_000),
})
const reread = useDebounced(() => void runs.refresh(), 300)
onUnmounted(listen({ event: (ev) => { if (ev.env === env.value.id && ev.type === 'job') reread() }, resync: reread }))

const jobs = computed(() => Object.entries(env.value.components).filter(([, c]) => c.stage === 'on-demand').map(([n]) => n).sort())
const reason = computed(() => blocked('run-job', env.value) ?? (jobs.value.length ? undefined : 'It has no job with stage on-demand.'))
const run = () => openDialog(RunJobDialog, { env: env.value.name, jobs: jobs.value, after: reread })
const stages = { migrate: 'Migrate step', bootstrap: 'Bootstrap step', seed: 'Seed step', 'on-demand': 'On demand' }
</script>

<template>
  <AppPanel title="Job runs">
    <template #head><p v-if="reason" id="job-why" class="hint">{{ reason }}</p></template>
    <template v-if="env.role !== 'reader'" #actions><button type="button" class="outline-button" :disabled="!!reason" aria-describedby="job-why" @click="run"><AppIcon name="play" small />Run a job</button></template>
    <LoadState :of="runs" what="job runs" v-slot="{ data }">
      <EmptyState v-if="!data.length" title="No job has run here yet">Migrations and other jobs of this environment show up here with their logs and reports.</EmptyState>
      <table v-else class="table folds">
        <caption class="sr-only">Job runs</caption>
        <thead><tr><th>Job</th><th>Result</th><th class="end">Revision</th><th>Commit</th><th>By</th><th class="end">Started</th><th class="end">Took</th><th><span class="sr-only">Log and report</span></th></tr></thead>
        <tbody>
          <tr v-for="r in data" :key="r.id">
            <td class="whole"><span class="font-medium">{{ r.component }}</span>{{ ' ' }}<span v-if="r.automatic" class="tag" title="Bento started it by itself to test the revision">Automatic</span><p class="hint">{{ stages[r.stage] }}</p></td>
            <td data-label="Result"><StateMark :state="r.state" /><p v-if="r.exit_code" class="hint">Exit code {{ r.exit_code }}</p><p v-if="r.problem" class="hint wrap-anywhere">{{ sentence(r.problem) }}</p></td>
            <td data-label="Revision" class="end tabular-nums">{{ r.revision }}</td>
            <td data-label="Commit"><code class="code" :title="r.commit">{{ short(r.commit) }}</code></td>
            <td data-label="By" class="whole wrap-anywhere">{{ actor(r.actor).id }}</td>
            <td data-label="Started" class="end whitespace-nowrap tabular-nums" :title="exact(r.started_at)">{{ ago(r.started_at, now) }}</td>
            <td data-label="Took" class="end whitespace-nowrap tabular-nums">{{ jobDuration(r, now) }}</td>
            <td class="buttons"><span class="inline-flex">
              <button v-if="r.report_ref" type="button" class="quiet-button" @click="openDialog(ReportDialog, { env: env.name, job: r })">Report<span class="sr-only"> of {{ r.component }}, {{ ago(r.started_at, now) }}</span></button>
              <RouterLink v-if="r.log_ref" class="quiet-button" :to="{ name: 'logs', params: { env: env.name }, query: { component: r.component, instance: r.log_ref } }">Log<span class="sr-only"> of {{ r.component }}, {{ ago(r.started_at, now) }}</span></RouterLink>
            </span></td>
          </tr>
        </tbody>
      </table>
    </LoadState>
  </AppPanel>
</template>
