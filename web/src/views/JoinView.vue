<script setup lang="ts">
import { computed, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { api } from '../api.ts'
import { useResource, notify, useTask } from '../ui.ts'
import AppIcon from '../components/AppIcon.vue'
import EmptyState from '../components/EmptyState.vue'
import ErrorNotice from '../components/ErrorNotice.vue'
import LoadState from '../components/LoadState.vue'
import StateMark from '../components/StateMark.vue'

const route = useRoute()
const router = useRouter()
const one = (k: string) => (typeof route.query[k] === 'string' ? (route.query[k] as string) : '')
/** The links of the suggestion comments say number; pr is the shorter way to write one by hand. */
const number = computed(() => one('number') || one('pr'))
const link = computed(() => ({ env: one('env'), repo: one('repo'), pr: /^[1-9]\d*$/.test(number.value) ? Number(number.value) : 0 }))
const complete = computed(() => !!(link.value.env && link.value.repo && link.value.pr))

const view = useResource(async () => {
  if (!complete.value) return undefined
  const [env, catalog] = await Promise.all([api.environment(link.value.env), api.catalog()])
  return {
    env,
    components: Object.entries(catalog.components).filter(([, d]) => d.repository === link.value.repo && d.scope !== 'shared').map(([n]) => n).sort(),
    joined: env.members.some((m) => m.repo === link.value.repo && m.number === link.value.pr),
    other: env.members.find((m) => m.repo === link.value.repo && m.number !== link.value.pr && m.state === 'open'),
  }
}, { key: () => JSON.stringify(link.value) })
const task = useTask()
const pull = computed(() => `${link.value.repo} #${link.value.pr}`)
const done = ref(false)
/** The server knows who opened the pull request, so it decides; this only prepares people for a refusal. */
const onlyAuthors = computed(() => !!view.data.value && view.data.value.env.role !== 'owner')
const refused = computed(() => {
  const env = view.data.value?.env
  if (!env) return undefined
  if (env.state === 'destroying') return `${env.name} is being destroyed.`
  return undefined
})

async function join() {
  if (!(await task.run(() => api.join(link.value.env, link.value.repo, link.value.pr)))) return
  done.value = true
  notify(`Added ${pull.value} to ${link.value.env}.`)
  void router.replace(`/environments/${link.value.env}`)
}
</script>

<template>
  <div class="mx-auto mt-[8vh] w-full max-w-lg px-4 pb-10">
    <EmptyState v-if="!complete" title="This link is not complete">
      A link that adds a pull request names an environment, a repository and a number. Open it again from the comment on the pull request.
      <template #action><RouterLink to="/environments" class="main-button">Show environments</RouterLink></template>
    </EmptyState>
    <EmptyState v-else-if="view.error.value?.reason === 'not_found'" :title="`${link.env} does not exist any more`">
      It was destroyed after the link was made. Comment <code class="code">/bento up</code> on the pull request to give it an environment of its own.
      <template #action><RouterLink to="/environments" class="main-button">Show environments</RouterLink></template>
    </EmptyState>
    <template v-else>
      <h1 class="px-1 text-xl leading-tight font-semibold tracking-tight text-balance wrap-anywhere">Add {{ pull }} to {{ link.env }}?</h1>
      <div class="card mt-4 overflow-clip">
        <LoadState :of="view" what="the environment" v-slot="{ data }">
          <div v-if="data" class="space-y-3 p-4 text-sm">
            <p class="flex flex-wrap items-center gap-x-3 text-ui"><span class="font-medium">{{ data.env.name }}</span><StateMark :state="data.env.state" /></p>
            <p v-if="data.joined">{{ pull }} is already part of it.</p>
            <template v-else>
              <p v-if="data.components.length" class="text-pretty">{{ data.components.length === 1 ? 'This component switches' : 'These components switch' }} to the branch of the pull request and {{ data.components.length === 1 ? 'is' : 'are' }} deployed again: <span class="font-medium">{{ data.components.join(', ') }}</span>.</p>
              <p v-else class="text-pretty">The catalog names no component from {{ link.repo }}, so nothing would be deployed yet.</p>
              <p class="text-pretty">From then on it follows every push. When the pull request is completed or abandoned, it leaves by itself. The data stays.</p>
              <p v-if="data.other" class="notice notice-warn"><AppIcon name="alert" /><span>{{ data.other.repo }} #{{ data.other.number }} is already in this environment. Two open pull requests of one repository are a conflict, and the environment stays as it is until one leaves.</span></p>
              <p v-if="onlyAuthors && !refused" class="notice"><AppIcon name="info" /><span>You can add it if you opened the pull request. Otherwise ask an owner of {{ data.env.name }}.</span></p>
              <p v-if="refused" class="notice"><AppIcon name="info" /><span>{{ refused }}</span></p>
            </template>
            <ErrorNotice v-if="task.error.value" :error="task.error.value" />
            <div class="flex flex-wrap gap-2 pt-1">
              <button v-if="!data.joined && !refused" type="button" class="main-button" :disabled="task.busy.value || done" @click="join">Add {{ pull }}</button>
              <RouterLink :to="`/environments/${data.env.name}`" :class="data.joined ? 'main-button' : 'outline-button-large'">Open {{ data.env.name }}</RouterLink>
            </div>
          </div>
        </LoadState>
      </div>
    </template>
  </div>
</template>
