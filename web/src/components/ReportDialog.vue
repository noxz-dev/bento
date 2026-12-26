<script setup lang="ts">
import { api, type JobRun } from '../api.ts'
import { isText } from '../reports.ts'
import { closeDialog, useResource } from '../ui.ts'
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
      <p v-if="!isText(data)">This report holds several files, or one that is not text. Download it to read it.</p>
      <template v-else>
      <p v-if="data.length > most" class="hint">This is the beginning. Download the report to read all of it.</p>
      <pre tabindex="0" aria-label="Report" class="focus-ring overflow-auto rounded-lg bg-zinc-100 px-3 py-2 font-mono text-xs leading-relaxed wrap-anywhere whitespace-pre-wrap dark:bg-zinc-900">{{ data.slice(0, most) }}</pre>
      </template>
    </LoadState>
    <template #footer>
      <a class="outline-button-large" :href="api.reportUrl(env, job.id)" download><AppIcon name="download" small />Download report</a>
      <button type="button" class="main-button" @click="closeDialog">Done</button>
    </template>
  </AppDialog>
</template>
