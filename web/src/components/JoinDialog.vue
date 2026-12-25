<script setup lang="ts">
import { computed, ref } from 'vue'
import { api, type PullRequest, type Status } from '../api.ts'
import { person } from '../format.ts'
import { clash, matches, pullId, pullName } from '../pulls.ts'
import { closeDialog, openDialog, useResource } from '../ui.ts'
import AppDialog from './AppDialog.vue'
import AppIcon from './AppIcon.vue'
import LoadState from './LoadState.vue'
import PullDialog from './PullDialog.vue'

/** Chooses open pull requests for an environment. The next dialog shows what they change. */
const { env } = defineProps<{ env: Status }>()
const list = useResource(api.pullRequests)
const search = ref('')
const chosen = ref<string[]>([])
/** What already runs here, by repository. */
const taken = computed(() => new Map(env.members.filter((m) => m.state === 'open').map((m) => [m.repo, m])))
const offered = computed(() => (list.data.value?.pull_requests ?? []).filter((p) => !taken.value.has(p.repo)))
const shown = computed(() => offered.value.filter((p) => matches(p, search.value) || chosen.value.includes(pullId(p))))
const pulls = computed<PullRequest[]>(() => offered.value.filter((p) => chosen.value.includes(pullId(p))))
const both = computed(() => clash(pulls.value))
const go = () => openDialog(PullDialog, { pulls: pulls.value, into: env.name })
</script>

<template>
  <AppDialog :title="`Add pull requests to ${env.name}`" wide>
    <LoadState :of="list" what="the pull requests">
      <div class="search-box"><AppIcon name="search" small /><input v-model="search" type="search" aria-label="Search pull requests" autocomplete="off" spellcheck="false" placeholder="Title, number, branch or person"></div>
      <p v-if="!shown.length" class="hint py-4 text-center">{{ offered.length ? `Nothing matches “${search}”.` : 'There is no open pull request to add.' }}</p>
      <ul v-else class="card divided">
        <li v-for="p in shown" :key="pullId(p)">
          <label class="flex cursor-pointer items-start gap-2.5 px-3 py-2 text-ui hover:bg-zinc-50 dark:hover:bg-zinc-700/40">
            <input v-model="chosen" type="checkbox" :value="pullId(p)" class="mt-1 size-3.5 shrink-0 accent-accent-600 dark:accent-accent-400">
            <span class="min-w-0 wrap-anywhere">
              <span class="font-medium">{{ pullName(p) }}</span> {{ p.title }}
              <span class="hint block">{{ person(p.author) }}, {{ p.branch }}<template v-if="p.environment">, now in {{ p.environment.name }}</template></span>
            </span>
          </label>
        </li>
      </ul>
      <p v-if="taken.size" class="hint">{{ [...taken.values()].map(pullName).join(', ') }} {{ taken.size === 1 ? 'is' : 'are' }} here already. Others of {{ taken.size === 1 ? 'that repository' : 'those repositories' }} are left out, because an environment runs one of each.</p>
    </LoadState>
    <p v-if="both" class="notice notice-warn"><AppIcon name="alert" /><span>{{ pullName(both[0]) }} and {{ pullName(both[1]) }} are of one repository. An environment runs one of them.</span></p>
    <template #footer>
      <button type="button" class="outline-button-large" @click="closeDialog">Cancel</button>
      <button type="button" class="main-button" :disabled="!pulls.length || !!both" @click="go">Continue</button>
    </template>
  </AppDialog>
</template>
