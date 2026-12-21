<script setup lang="ts">
import { computed } from 'vue'
import type { Status } from '../api.ts'
import { act } from '../actions.ts'
import { nextSteps } from '../access.ts'
import { useEnv } from '../env.ts'
import { ago, exact, sentence, short } from '../format.ts'
import { me } from '../session.ts'
import { now } from '../ui.ts'
import AppIcon from './AppIcon.vue'

const { env } = defineProps<{ env: Status }>()
const { catalog, refresh } = useEnv()
const steps = computed(() => nextSteps(env, me.value.identity, catalog.value))
const buttons = computed(() => steps.value.filter((s) => s.kind !== 'note'))
const notes = computed(() => steps.value.flatMap((s) => (s.kind === 'note' ? [s.text] : s.kind === 'do' && s.blocked ? [`${s.label}: ${s.blocked}`] : [])))
const component = computed(() => env.problem?.component)
/** describe names the failed log and the one it replaced as API paths. */
function logLink(path: string | undefined) {
  const q = path?.includes('?') ? new URLSearchParams(path.slice(path.indexOf('?'))) : undefined
  return q?.get('component') ? { name: 'logs', params: { env: env.name }, query: { component: q.get('component')!, instance: q.get('instance') ?? undefined } } : undefined
}
const previous = computed(() => logLink(env.previous_logs))
</script>

<template>
  <section class="problem" :class="env.state === 'failed' ? 'bad' : 'warn'" aria-labelledby="problem">
    <AppIcon name="alert" :size="20" />
    <div class="stack tight">
      <h2 id="problem" class="wrap-any">{{ sentence(env.message || env.problem?.message || '') }}</h2>
      <p v-if="env.hint">{{ env.hint }}</p>
      <ul v-if="env.problem?.missing?.length" class="missing" aria-label="Migrations"><li v-for="m in env.problem.missing" :key="m"><code class="wrap-any">{{ m }}</code></li></ul>
      <p class="small secondary">
        <template v-if="component">{{ component }} at <code>{{ short(env.components[component]?.commit) }}</code>, </template>
        <code>{{ env.reason || env.problem?.reason }}</code><template v-if="env.problem?.since">, <span :title="exact(env.problem.since)">{{ ago(env.problem.since, now) }}</span></template><template v-if="(env.problem?.attempts ?? 0) > 1">, {{ env.problem!.attempts }} attempts</template>
      </p>
      <div class="row next">
        <template v-for="(s, i) in buttons" :key="i">
          <RouterLink v-if="s.kind === 'logs'" class="btn" :to="logLink(env.logs) ?? { name: 'logs', params: { env: env.name }, query: { component: s.component } }">{{ s.label }}</RouterLink>
          <a v-else-if="s.kind === 'link'" class="btn" :href="s.href" target="_blank" rel="noopener">{{ s.label }}<AppIcon name="external" :size="14" /></a>
          <RouterLink v-else-if="s.kind === 'mine'" class="btn" to="/environments?show=mine">{{ s.label }}</RouterLink>
          <button v-else-if="s.kind === 'do' && !s.blocked" type="button" class="btn" @click="act(s.action, env, { after: refresh })">{{ s.label }}</button>
        </template>
        <RouterLink v-if="previous" class="btn quiet" :to="previous">Read the log it replaced</RouterLink>
      </div>
      <p v-for="n in notes" :key="n" class="small">{{ n }}</p>
    </div>
  </section>
</template>

<style scoped>
.problem { display: flex; gap: 0.75rem; padding: 0.9rem 1rem; border-radius: var(--radius-cell); color: var(--color-text-primary); }
.problem.bad { background: var(--color-bad-bg); }
.problem.warn { background: var(--color-warn-bg); }
.bad > svg { color: var(--color-bad-text); }
.warn > svg { color: var(--color-warn-text); }
.stack { min-width: 0; }
.missing { list-style: disc; padding-inline-start: 1.1rem; }
.next { margin-top: 0.35rem; }
.next:empty { display: none; }
</style>
