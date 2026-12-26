<script setup lang="ts">
import { computed } from 'vue'
import type { JobRun, TestCase } from '../api.ts'
import { useEnv } from '../env.ts'
import { idOf, viewQuery } from '../testReport.ts'
import ProgramOutput from './ProgramOutput.vue'
import ReportFiles from './ReportFiles.vue'
import StateMark from './StateMark.vue'

const { test, run } = defineProps<{ test: TestCase; run?: JobRun }>()
const { env } = useEnv()
const name = computed(() => (test.whole_job ? 'The whole job' : test.name))
/** The page of the run, open at this test. */
const report = computed(() => ({ name: 'report', params: { env: env.value.name, run: test.run }, query: test.whole_job ? {} : viewQuery({ open: idOf(test) }) }))
const files = computed(() => test.files.map((f) => ({ run: test.run, name: f })))
</script>

<template>
  <li class="space-y-1.5 px-3.5 py-2.5">
    <div class="flex flex-wrap items-start gap-x-3 gap-y-1">
      <div class="min-w-0 flex-1 basis-56 pt-1">
        <p class="wrap-anywhere"><span class="font-medium">{{ name }}</span>{{ ' ' }}<span v-if="test.new && !test.whole_job" class="tag" title="Main does not have this test">New</span></p>
        <p v-if="test.class" class="hint wrap-anywhere">{{ test.class }}</p>
      </div>
      <span class="flex min-h-7 items-center gap-1.5">
        <StateMark :state="test.result" />
        <RouterLink v-if="run?.report_ref" class="quiet-button" :to="report">Report<span class="sr-only"> on “{{ name }}”</span></RouterLink>
        <RouterLink v-if="run?.log_ref" class="quiet-button" :to="{ name: 'logs', params: { env: env.name }, query: { component: run.component, instance: run.log_ref } }">Log<span class="sr-only"> of the run in which “{{ name }}” failed</span></RouterLink>
      </span>
    </div>
    <ProgramOutput :text="test.message" />
    <ReportFiles :files="files" :of="`the failed test “${name}”`" />
  </li>
</template>
