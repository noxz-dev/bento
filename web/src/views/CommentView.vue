<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { api, type PreviewCommentResult } from '../api.ts'
import { sentence } from '../format.ts'
import { commentTarget } from '../pulls.ts'
import { canCapture, capture, fromFile } from '../screenshot.ts'
import { asApiError, useResource, useTask } from '../ui.ts'
import AppIcon from '../components/AppIcon.vue'
import EmptyState from '../components/EmptyState.vue'
import ErrorNotice from '../components/ErrorNotice.vue'
import LoadState from '../components/LoadState.vue'

// The bar in a preview opens this page in a window of its own. The query comes
// from a page that branch code controls, so it is only shown, never trusted.
const route = useRoute()
const one = (k: string) => (typeof route.query[k] === 'string' ? (route.query[k] as string) : '')
const place = computed(() => ({ env: one('env'), expose: one('expose'), path: one('path') || '/', element: one('element'), width: Number(one('w')) || 0, height: Number(one('h')) || 0 }))

const view = useResource(async () => {
  if (!place.value.env || !place.value.expose) return undefined
  const [env, catalog] = await Promise.all([api.environment(place.value.env), api.catalog()])
  return { pulls: env.members.filter((m) => m.state === 'open'), first: commentTarget(env, catalog, place.value.expose) }
}, { key: () => place.value.env + ' ' + place.value.expose })

const pull = ref('')
const text = ref('')
const picture = ref('')
const pictureError = ref('')
const taking = ref(false)
const file = ref<HTMLInputElement>()
const sent = ref<PreviewCommentResult & { name: string }>()
const task = useTask()
const pulls = computed(() => view.data.value?.pulls ?? [])
const chosen = computed(() => pulls.value.find((m) => `${m.repo} #${m.number}` === pull.value))
watch(() => view.data.value?.first, (m) => { if (m && !chosen.value) pull.value = `${m.repo} #${m.number}` }, { immediate: true })

async function add(work: () => Promise<string | undefined>) {
  if (taking.value) return
  taking.value = true
  pictureError.value = ''
  try {
    picture.value = await work() ?? picture.value
  } catch (e) {
    pictureError.value = asApiError(e).message
  } finally {
    taking.value = false
  }
}
function paste(e: ClipboardEvent) {
  const image = [...e.clipboardData?.files ?? []].find((f) => f.type.startsWith('image/'))
  if (!image || sent.value) return
  e.preventDefault()
  void add(() => fromFile(image))
}
function choose() {
  const picked = file.value?.files?.[0]
  if (picked) void add(() => fromFile(picked))
  if (file.value) file.value.value = '' // the same file can be chosen again
}
onMounted(() => window.addEventListener('paste', paste))
onUnmounted(() => window.removeEventListener('paste', paste))

const ready = computed(() => !!text.value.trim() && !!chosen.value && !taking.value)
async function send() {
  if (!ready.value) return
  const { env, ...where } = place.value
  const { repo, number } = chosen.value!
  const answer = await task.run(() => api.comment(env, { ...where, repo, number, text: text.value.trim(), screenshot: picture.value.split(',')[1] }))
  if (answer) sent.value = { ...answer, name: pull.value }
}
const close = () => window.close()
</script>

<template>
  <div class="mx-auto w-full max-w-lg px-4 py-5">
    <EmptyState v-if="!place.env || !place.expose" title="This page belongs to a preview">
      Open an environment, then choose Comment in the bar at the bottom of its page.
      <template #action><RouterLink to="/environments" class="main-button">Show environments</RouterLink></template>
    </EmptyState>
    <EmptyState v-else-if="sent" :title="`Comment added to ${sent.name}`">
      <span v-if="sent.screenshot_problem" class="block text-pretty">The screenshot is missing: the Git host did not accept it. {{ sentence(sent.screenshot_problem) }}</span>
      <span v-else>Everybody on the pull request can read it.</span>
      <template #action>
        <span class="flex flex-wrap justify-center gap-2">
          <a v-if="sent.url" class="outline-button-large" :href="sent.url" target="_blank" rel="noopener">Open pull request</a>
          <button type="button" class="main-button" @click="close">Close window</button>
        </span>
      </template>
    </EmptyState>
    <LoadState v-else :of="view" what="the environment">
      <EmptyState v-if="!pulls.length" :title="`${place.env} has no open pull request`">
        A comment needs one to go to.
        <template #action><RouterLink :to="`/environments/${place.env}`" class="main-button">Open {{ place.env }}</RouterLink></template>
      </EmptyState>
      <form v-else class="space-y-4" novalidate @submit.prevent="send">
        <h1 class="text-xl leading-tight font-semibold tracking-tight text-balance wrap-anywhere">Comment on {{ place.env }}</h1>
        <div class="space-y-1">
          <label for="comment-pull" class="label">Pull request</label>
          <select v-if="pulls.length > 1" id="comment-pull" v-model="pull" class="select-field w-full">
            <option v-for="m in pulls" :key="`${m.repo} #${m.number}`" :value="`${m.repo} #${m.number}`">{{ m.repo }} #{{ m.number }}: {{ m.title }}</option>
          </select>
          <output v-else id="comment-pull" class="block text-sm wrap-anywhere">{{ pull }}: {{ pulls[0]!.title }}</output>
        </div>
        <div class="space-y-1">
          <label for="comment-text" class="label">Comment</label>
          <textarea id="comment-text" v-model="text" class="field h-auto min-h-28 py-2" rows="5" maxlength="5000" @keydown.ctrl.enter="send" @keydown.meta.enter="send" />
        </div>
        <div class="space-y-2" role="group" aria-labelledby="comment-picture">
          <p id="comment-picture" class="label">Screenshot <span class="quiet font-normal">(optional)</span></p>
          <img v-if="picture" :src="picture" alt="The screenshot that goes along" class="max-h-56 w-full rounded-lg border border-zinc-200 object-contain dark:border-zinc-700/70">
          <div class="flex flex-wrap gap-1.5">
            <button v-if="canCapture()" type="button" class="outline-button" :disabled="taking" @click="add(capture)">{{ picture ? 'Capture again' : 'Capture the preview tab' }}</button>
            <button type="button" class="outline-button" :disabled="taking" @click="file?.click()">Choose a file</button>
            <button v-if="picture" type="button" class="quiet-button" @click="picture = ''">Remove</button>
          </div>
          <input ref="file" type="file" accept="image/*" hidden @change="choose">
          <p v-if="pictureError" class="mistake" role="alert">{{ pictureError }}</p>
          <p v-else class="hint">You can also paste one. Check that it shows nothing private.</p>
        </div>
        <dl class="card divide-y divide-zinc-200 text-ui dark:divide-zinc-700/70" aria-label="What goes along">
          <div class="flex gap-3 px-3.5 py-2"><dt class="quiet w-16 shrink-0">Page</dt><dd class="min-w-0 wrap-anywhere">{{ place.path }}</dd></div>
          <div v-if="place.element" class="flex gap-3 px-3.5 py-2"><dt class="quiet w-16 shrink-0">Element</dt><dd class="min-w-0 wrap-anywhere">{{ place.element }}</dd></div>
          <div v-if="place.width" class="flex gap-3 px-3.5 py-2"><dt class="quiet w-16 shrink-0">Window</dt><dd>{{ place.width }} × {{ place.height }}</dd></div>
        </dl>
        <ErrorNotice v-if="task.error.value" :error="task.error.value" />
        <div class="flex flex-wrap items-center justify-end gap-2">
          <p v-if="!text.trim()" class="hint mr-auto flex items-center gap-1"><AppIcon name="info" small />Write a comment first.</p>
          <button type="button" class="outline-button-large" @click="close">Cancel</button>
          <button type="submit" class="main-button" :disabled="!ready || task.busy.value">Add comment</button>
        </div>
      </form>
    </LoadState>
  </div>
</template>
