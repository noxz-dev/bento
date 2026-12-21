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
    <form id="job" class="stack" novalidate @submit.prevent="start">
      <div class="field"><label for="job-name">Job</label><select id="job-name" v-model="component" class="input"><option v-for="j in jobs" :key="j">{{ j }}</option></select></div>
      <div class="field">
        <label for="job-commit">Commit, optional</label>
        <input id="job-commit" v-model.trim="commit" class="input" autocomplete="off" spellcheck="false" :aria-invalid="wrong === 'commit'" aria-describedby="job-commit-hint" />
        <p id="job-commit-hint" :class="wrong === 'commit' ? 'error' : 'hint'">{{ wrong === 'commit' ? 'Enter all 40 characters of the commit.' : 'Runs the job image of this commit instead of the one in the environment.' }}</p>
      </div>
      <fieldset>
        <legend class="label">Parameters, optional</legend>
        <div v-for="(p, i) in params" :key="i" class="param">
          <input v-model.trim="p.name" class="input" autocomplete="off" autocapitalize="none" spellcheck="false" placeholder="GREP" :aria-label="`Name of parameter ${i + 1}`" :aria-invalid="wrong === 'params' && !!(p.name || p.value) && !/^[A-Za-z_][A-Za-z0-9_]*$/.test(p.name)" aria-describedby="params-hint" />
          <input v-model="p.value" class="input" autocomplete="off" spellcheck="false" placeholder="@checkout" :aria-label="`Value of parameter ${i + 1}`" />
        </div>
        <p id="params-hint" :class="wrong === 'params' ? 'error' : 'hint'">{{ wrong === 'params' ? 'Use letters, digits and underscores for names.' : 'The job reads GREP as BENTO_PARAM_GREP.' }}</p>
        <div><button type="button" class="btn quiet" @click="params.push({ name: '', value: '' })"><AppIcon name="plus" />Add a parameter</button></div>
      </fieldset>
    </form>
    <ErrorNotice v-if="task.error.value" :error="task.error.value" />
    <template #footer>
      <button type="button" class="btn" @click="closeDialog">Cancel</button>
      <button form="job" class="btn primary" :disabled="task.busy.value">Run {{ component }}</button>
    </template>
  </AppDialog>
</template>

<style scoped>
fieldset { display: grid; gap: 0.4rem; margin: 0; padding: 0; border: 0; min-width: 0; }
legend { padding: 0; margin-bottom: 0.25rem; }
.param { display: grid; grid-template-columns: 1fr 1.5fr; gap: 0.5rem; }
</style>
