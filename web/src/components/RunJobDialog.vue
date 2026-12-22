<script setup lang="ts">
import { nextTick, ref } from 'vue'
import { api, type JobRun } from '../api.ts'
import { isFullCommit } from '../format.ts'
import { closeDialog, notify, useTask } from '../ui.ts'
import AppDialog from './AppDialog.vue'
import AppIcon from './AppIcon.vue'
import ErrorNotice from './ErrorNotice.vue'

const { env, jobs, after } = defineProps<{ env: string; jobs: string[]; after?: (run: JobRun) => void }>()
const component = ref(jobs[0] ?? '')
const commit = ref('')
const params = ref([{ name: '', value: '' }])
const wrong = ref<'commit' | 'params'>()
const task = useTask()

async function start() {
  const filled = params.value.filter((p) => p.name || p.value)
  wrong.value = commit.value && !isFullCommit(commit.value) ? 'commit'
    : filled.some((p) => !/^[A-Za-z_][A-Za-z0-9_]*$/.test(p.name)) ? 'params' : undefined
  if (wrong.value) return void nextTick(() => document.querySelector<HTMLElement>('dialog [aria-invalid=true]')?.focus())
  const run = await task.run(() => api.runJob(env, {
    component: component.value, commit: commit.value || undefined,
    params: filled.length ? Object.fromEntries(filled.map((p) => [p.name.toUpperCase(), p.value])) : undefined,
  }))
  if (!run) return
  closeDialog()
  notify(`Started ${component.value}.`)
  after?.(run)
}
</script>

<template>
  <AppDialog title="Run a job">
    <form id="job" class="space-y-4" novalidate @submit.prevent="start">
      <div class="space-y-1"><label for="job-name" class="label">Job</label><select id="job-name" v-model="component" class="select-field"><option v-for="j in jobs" :key="j">{{ j }}</option></select></div>
      <div class="space-y-1">
        <label for="job-commit" class="label">Commit, optional</label>
        <input id="job-commit" v-model.trim="commit" class="field font-mono text-ui" autocomplete="off" spellcheck="false" :aria-invalid="wrong === 'commit'" aria-describedby="job-commit-hint">
        <p id="job-commit-hint" :class="wrong === 'commit' ? 'mistake' : 'hint'">{{ wrong === 'commit' ? 'Enter all 40 characters of the commit.' : 'Runs the job image of this commit instead of the one in the environment.' }}</p>
      </div>
      <fieldset class="min-w-0 space-y-2">
        <legend class="label">Parameters, optional</legend>
        <div v-for="(p, i) in params" :key="i" class="grid grid-cols-[1fr_1.5fr] gap-2">
          <input v-model.trim="p.name" class="field" autocomplete="off" autocapitalize="none" spellcheck="false" placeholder="GREP" :aria-label="`Name of parameter ${i + 1}`" :aria-invalid="wrong === 'params' && !!(p.name || p.value) && !/^[A-Za-z_][A-Za-z0-9_]*$/.test(p.name)" aria-describedby="params-hint">
          <input v-model="p.value" class="field" autocomplete="off" spellcheck="false" placeholder="@checkout" :aria-label="`Value of parameter ${i + 1}`">
        </div>
        <p id="params-hint" :class="wrong === 'params' ? 'mistake' : 'hint'">{{ wrong === 'params' ? 'Use letters, digits and underscores for names.' : 'The job reads GREP as BENTO_PARAM_GREP.' }}</p>
        <button type="button" class="quiet-button -ml-1.5" @click="params.push({ name: '', value: '' })"><AppIcon name="plus" small />Add a parameter</button>
      </fieldset>
    </form>
    <ErrorNotice v-if="task.error.value" :error="task.error.value" />
    <template #footer>
      <button type="button" class="outline-button-large" @click="closeDialog">Cancel</button>
      <button form="job" class="main-button" :disabled="task.busy.value">Run {{ component }}</button>
    </template>
  </AppDialog>
</template>
