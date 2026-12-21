<script setup lang="ts">
import { api, type JobRun } from '../api.ts'
import { useResource } from '../ui.ts'
import AppDialog from './AppDialog.vue'
import AppIcon from './AppIcon.vue'
import LoadState from './LoadState.vue'
const { env, job } = defineProps<{ env: string; job: JobRun }>()
const report = useResource(() => api.report(env, job.id))
const most = 200_000
</script>

<template>
  <AppDialog :title="`Report of ${job.component}, revision ${job.revision}`" wide>
    <LoadState :of="report" what="the report" v-slot="{ data }">
      <p v-if="data.length > most" class="hint">This is the beginning. Download the report to read all of it.</p>
      <pre tabindex="0" aria-label="Report">{{ data.slice(0, most) }}</pre>
    </LoadState>
    <template #footer><a class="btn" :href="api.reportUrl(env, job.id)" download><AppIcon name="download" />Download report</a></template>
  </AppDialog>
</template>

<style scoped>
pre { margin: 0; padding: 0.75rem; max-height: 28rem; overflow: auto; border-radius: var(--radius-control); background: var(--color-bg-sunken); font-size: 0.8125rem; white-space: pre-wrap; overflow-wrap: anywhere; }
</style>
