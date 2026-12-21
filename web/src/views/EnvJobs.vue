<script setup lang="ts">
import { computed, onUnmounted } from 'vue'
import { api } from '../api.ts'
import { blocked } from '../access.ts'
import { useEnv } from '../env.ts'
import { actor, ago, exact, jobDuration, short } from '../format.ts'
import { listen } from '../live.ts'
import { me } from '../session.ts'
import { now, openDialog, useDebounced, useResource } from '../ui.ts'
import AppIcon from '../components/AppIcon.vue'
import EmptyState from '../components/EmptyState.vue'
import LoadState from '../components/LoadState.vue'
import ReportDialog from '../components/ReportDialog.vue'
import RunJobDialog from '../components/RunJobDialog.vue'
import StateMark from '../components/StateMark.vue'

const { env, catalog } = useEnv()
const runs = useResource(() => api.jobs(env.value.name), {
  key: () => env.value.id,
  every: (runs) => (runs?.some((r) => r.state === 'running') ? 3000 : 30_000),
})
const reread = useDebounced(() => void runs.refresh(), 300)
onUnmounted(listen({ event: (ev) => { if (ev.env === env.value.id && ev.type === 'job') reread() }, resync: reread }))

const jobs = computed(() => Object.entries(catalog.value?.components ?? {}).filter(([, d]) => d.kind === 'job' && d.stage === 'on-demand').map(([n]) => n).sort())
const reason = computed(() => blocked('run-job', env.value, me.value.identity) ?? (catalog.value && !jobs.value.length ? 'The catalog has no job with stage on-demand.' : undefined))
const run = () => openDialog(RunJobDialog, { env: env.value.name, jobs: jobs.value, after: reread })
const stages = { migrate: 'Migrate step', bootstrap: 'Bootstrap step', seed: 'Seed step', 'on-demand': 'On demand' }
</script>

<template>
  <div class="box adapt">
    <section class="cell flush">
      <div class="cell-head">
        <h2>Job runs</h2>
        <p v-if="reason" id="job-why" class="secondary">{{ reason }}</p>
        <button v-if="env.role !== 'reader'" type="button" class="btn primary push" :disabled="!!reason || !catalog" aria-describedby="job-why" @click="run"><AppIcon name="play" />Run a job</button>
      </div>
      <LoadState :of="runs" what="job runs" inset v-slot="{ data }">
        <EmptyState v-if="!data.length" title="No job has run here yet">Migrations and other jobs of this environment show up here with their logs and reports.</EmptyState>
        <table v-else class="table folds">
          <caption class="sr-only">Job runs</caption>
          <thead><tr><th>Job</th><th>Result</th><th>Revision</th><th>Commit</th><th>Started</th><th class="end">Took</th><th>By</th><th><span class="sr-only">Log and report</span></th></tr></thead>
          <tbody>
            <tr v-for="r in data" :key="r.id">
              <td class="whole"><b>{{ r.component }}</b><p class="small secondary">{{ stages[r.stage] ?? r.stage }}</p></td>
              <td data-label="Result"><StateMark :state="r.state" /><p v-if="r.exit_code" class="small secondary">Exit code {{ r.exit_code }}</p></td>
              <td data-label="Revision" class="num">{{ r.revision }}</td>
              <td data-label="Commit"><code :title="r.commit">{{ short(r.commit) }}</code></td>
              <td data-label="Started" class="num" :title="exact(r.started_at)">{{ ago(r.started_at, now) }}</td>
              <td data-label="Took" class="end num">{{ jobDuration(r, now) }}</td>
              <td data-label="By" class="wrap-any whole">{{ actor(r.actor).id }}</td>
              <td class="end nowrap buttons">
                <RouterLink v-if="r.log_ref" class="btn quiet" :to="{ name: 'logs', params: { env: env.name }, query: { component: r.component, instance: r.log_ref } }">Log<span class="sr-only"> of {{ r.component }}, {{ ago(r.started_at, now) }}</span></RouterLink>
                <button v-if="r.report_ref" type="button" class="btn quiet" @click="openDialog(ReportDialog, { env: env.name, job: r })">Report<span class="sr-only"> of {{ r.component }}, {{ ago(r.started_at, now) }}</span></button>
              </td>
            </tr>
          </tbody>
        </table>
      </LoadState>
    </section>
  </div>
</template>

<style scoped>
b { font-weight: 650; }
</style>
