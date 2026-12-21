<script setup lang="ts">
import { computed, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { api } from '../api.ts'
import { useResource, notify, useTask } from '../ui.ts'
import EmptyState from '../components/EmptyState.vue'
import ErrorNotice from '../components/ErrorNotice.vue'
import LoadState from '../components/LoadState.vue'
import StateMark from '../components/StateMark.vue'

const route = useRoute()
const router = useRouter()
const one = (k: string) => (typeof route.query[k] === 'string' ? (route.query[k] as string) : '')
const link = computed(() => ({ env: one('env'), repo: one('repo'), pr: /^[1-9]\d*$/.test(one('pr')) ? Number(one('pr')) : 0 }))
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

async function join() {
  if (!(await task.run(() => api.join(link.value.env, link.value.repo, link.value.pr)))) return
  done.value = true
  notify(`Added ${pull.value} to ${link.value.env}.`)
  void router.replace(`/environments/${link.value.env}`)
}
</script>

<template>
  <div class="page narrow">
    <EmptyState v-if="!complete" title="This link is not complete">
      A link that adds a pull request names an environment, a repository and a number. Open it again from the comment on the pull request.
      <template #action><RouterLink to="/environments" class="btn primary">Show environments</RouterLink></template>
    </EmptyState>
    <template v-else>
      <h1>Add {{ pull }} to {{ link.env }}?</h1>
      <EmptyState v-if="view.error.value?.reason === 'not_found'" :title="`${link.env} does not exist any more`">
        It was destroyed after the suggestion was posted. Comment <code>/bento up</code> on the pull request to give it an environment of its own.
        <template #action><RouterLink to="/environments" class="btn primary">Show environments</RouterLink></template>
      </EmptyState>
      <LoadState v-else :of="view" what="the environment" :rows="4" v-slot="{ data }">
        <div v-if="data" class="box">
          <section class="cell stack">
            <div class="row"><b>{{ data.env.name }}</b><StateMark :state="data.env.state" /></div>
            <template v-if="data.joined"><p>{{ pull }} is already part of it.</p></template>
            <template v-else>
              <p v-if="data.components.length">{{ data.components.length === 1 ? 'This component switches' : 'These components switch' }} to the branch of the pull request and {{ data.components.length === 1 ? 'is' : 'are' }} deployed again: <b>{{ data.components.join(', ') }}</b>.</p>
              <p v-else>The catalog names no component from {{ link.repo }}, so nothing would be deployed yet.</p>
              <p>From then on it follows every push. When the pull request is completed or abandoned, it leaves by itself. The data stays.</p>
              <p v-if="data.other" class="notice warn">{{ data.other.repo }} #{{ data.other.number }} is already in this environment. Two open pull requests of one repository are a conflict, and the environment stays as it is until one leaves.</p>
              <p v-if="data.env.role !== 'owner'" class="notice">Only an owner of {{ data.env.name }} can add a pull request with this link. You can also comment <code>/bento join {{ data.env.name }}</code> on the pull request.</p>
            </template>
            <ErrorNotice v-if="task.error.value" :error="task.error.value" />
            <div class="row">
              <button v-if="!data.joined && data.env.role === 'owner'" type="button" class="btn primary" :disabled="task.busy.value || done" @click="join">Add {{ pull }}</button>
              <RouterLink :to="`/environments/${data.env.name}`" class="btn" :class="{ primary: data.joined }">Open {{ data.env.name }}</RouterLink>
            </div>
          </section>
        </div>
      </LoadState>
    </template>
  </div>
</template>

<style scoped>
.narrow { max-width: 42rem; margin: 6vh auto 0; }
b { font-weight: 650; }
</style>
