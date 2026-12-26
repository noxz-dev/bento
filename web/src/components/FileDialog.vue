<script setup lang="ts">
import { computed, ref } from 'vue'
import { api, type TestFile } from '../api.ts'
import { baseName, isPicture, isText } from '../reports.ts'
import { closeDialog, useResource } from '../ui.ts'
import AppDialog from './AppDialog.vue'
import AppIcon from './AppIcon.vue'
import LoadState from './LoadState.vue'
import ProgramOutput from './ProgramOutput.vue'

/** The files that a job left in its report, one at a time. */
const { env, files, at = 0 } = defineProps<{ env: string; files: { file: TestFile; alt: string }[]; at?: number }>()
const current = ref(at)
const file = computed(() => files[current.value]!.file)
const alt = computed(() => files[current.value]!.alt)
const go = (by: number) => { current.value = Math.min(files.length - 1, Math.max(0, current.value + by)) }

const url = computed(() => api.reportFileUrl(env, file.value))
const text = useResource(async () => (isPicture(file.value.name) ? '' : await api.reportFile(env, file.value)), { key: () => current.value })
/** Those that only call themselves a picture. */
const refused = ref(new Set<number>())
const most = 200_000
</script>

<template>
  <AppDialog :title="baseName(file.name)" :wide="!isPicture(file.name)" :huge="isPicture(file.name)" @keydown.left="go(-1)" @keydown.right="go(1)">
    <p class="hint wrap-anywhere">{{ file.name }}</p>
    <template v-if="isPicture(file.name)">
      <p v-if="refused.has(current)">This file is not a picture. Download it to look at it.</p>
      <img v-else :key="url" :src="url" :alt="alt" class="picture mx-auto max-h-[max(16rem,100dvh-13rem)] max-w-full rounded-lg object-contain" @error="refused.add(current)">
    </template>
    <LoadState v-else :of="text" what="the file" v-slot="{ data }">
      <p v-if="!data">This file is empty.</p>
      <p v-else-if="!isText(data)">This file is not text. Download it to look at it.</p>
      <template v-else>
        <p v-if="data.length > most" class="hint">This is the beginning. Download the file to read all of it.</p>
        <ProgramOutput :text="data.slice(0, most)" tall />
      </template>
    </LoadState>
    <template #footer>
      <!-- At an end the button stays, so that the focus does. -->
      <div v-if="files.length > 1" role="group" aria-label="Files" class="mr-auto flex items-center gap-1 max-sm:w-full">
        <button type="button" class="icon-button size-8 aria-disabled:opacity-35" aria-label="Previous file" aria-keyshortcuts="ArrowLeft" title="Previous file (←)" :aria-disabled="current === 0" @click="go(-1)"><AppIcon name="back" /></button>
        <p role="status" class="quiet min-w-14 text-center text-ui tabular-nums"><span class="sr-only">{{ baseName(file.name) }}, </span>{{ current + 1 }} of {{ files.length }}</p>
        <button type="button" class="icon-button size-8 aria-disabled:opacity-35" aria-label="Next file" aria-keyshortcuts="ArrowRight" title="Next file (→)" :aria-disabled="current === files.length - 1" @click="go(1)"><AppIcon name="back" class="rotate-180" /></button>
      </div>
      <a v-if="isPicture(file.name)" class="outline-button-large" :href="url" target="_blank" rel="noopener">Full size<AppIcon name="external" small /><span class="sr-only">, in a new tab</span></a>
      <a class="outline-button-large" :href="url" :download="baseName(file.name)"><AppIcon name="download" small />Download file</a>
      <button type="button" class="main-button" @click="closeDialog">Done</button>
    </template>
  </AppDialog>
</template>
