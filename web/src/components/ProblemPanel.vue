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
import ProgramOutput from './ProgramOutput.vue'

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
  <section class="notice py-3" :class="env.state === 'failed' ? 'notice-bad' : 'notice-warn'" aria-labelledby="problem">
    <AppIcon name="alert" />
    <div class="min-w-0 flex-1 space-y-1">
      <h2 id="problem" class="text-sm font-semibold wrap-anywhere">{{ sentence(env.message || env.problem?.message || '') }}</h2>
      <p v-if="env.hint" class="text-pretty">{{ env.hint }}</p>
      <ProgramOutput :text="env.output || env.problem?.output" />
      <ul v-if="env.problem?.missing?.length" class="list-disc pl-4" aria-label="Migrations"><li v-for="m in env.problem.missing" :key="m"><code class="code wrap-anywhere">{{ m }}</code></li></ul>
      <p class="text-xs text-zinc-600 dark:text-zinc-300">
        <template v-if="component">{{ component }} at <code class="code">{{ short(env.components[component]?.commit) }}</code>, </template>
        <code class="code">{{ env.reason || env.problem?.reason }}</code><template v-if="env.problem?.since">, <span :title="exact(env.problem.since)">{{ ago(env.problem.since, now) }}</span></template><template v-if="(env.problem?.attempts ?? 0) > 1">, {{ env.problem!.attempts }} attempts</template>
      </p>
      <p v-for="n in notes" :key="n" class="text-xs">{{ n }}</p>
      <div class="flex flex-wrap gap-1.5 pt-1.5 empty:hidden">
        <template v-for="(s, i) in buttons" :key="i">
          <RouterLink v-if="s.kind === 'logs'" class="next" :to="logLink(env.logs) ?? { name: 'logs', params: { env: env.name }, query: { component: s.component } }">{{ s.label }}</RouterLink>
          <a v-else-if="s.kind === 'link'" class="next" :href="s.href" target="_blank" rel="noopener">{{ s.label }}<AppIcon name="external" small /></a>
          <RouterLink v-else-if="s.kind === 'mine'" class="next" to="/environments?show=mine">{{ s.label }}</RouterLink>
          <button v-else-if="s.kind === 'do' && !s.blocked" type="button" class="next" @click="act(s.action, env, { after: refresh })">{{ s.label }}</button>
        </template>
        <RouterLink v-if="previous" class="next" :to="previous">Read the log it replaced</RouterLink>
      </div>
    </div>
  </section>
</template>

<style scoped>
@reference '../style.css';
/* On a tint the outline needs its own ground. */
.next { @apply outline-button bg-white dark:bg-zinc-900; }
</style>
