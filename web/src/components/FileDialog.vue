<script setup lang="ts">
import { api, type TestFile } from '../api.ts'
import { baseName, isPicture, isText } from '../reports.ts'
import { closeDialog, useResource } from '../ui.ts'
import AppDialog from './AppDialog.vue'
import AppIcon from './AppIcon.vue'
import LoadState from './LoadState.vue'
import ProgramOutput from './ProgramOutput.vue'

/** A file that a job left in its report. */
const { env, file, alt } = defineProps<{ env: string; file: TestFile; alt: string }>()
const url = api.reportFileUrl(env, file)
const text = useResource(async () => (isPicture(file.name) ? '' : await api.reportFile(env, file)))
const most = 200_000
</script>

<template>
  <AppDialog :title="baseName(file.name)" wide>
    <p class="hint wrap-anywhere">{{ file.name }}</p>
    <img v-if="isPicture(file.name)" :src="url" :alt="alt" class="mx-auto max-w-full rounded-lg border border-zinc-200 dark:border-zinc-700">
    <LoadState v-else :of="text" what="the file" v-slot="{ data }">
      <p v-if="!data">This file is empty.</p>
      <p v-else-if="!isText(data)">This file is not text. Download it to look at it.</p>
      <template v-else>
        <p v-if="data.length > most" class="hint">This is the beginning. Download the file to read all of it.</p>
        <ProgramOutput :text="data.slice(0, most)" tall />
      </template>
    </LoadState>
    <template #footer>
      <a v-if="isPicture(file.name)" class="outline-button-large" :href="url" target="_blank" rel="noopener">Full size<AppIcon name="external" small /><span class="sr-only">, in a new tab</span></a>
      <a class="outline-button-large" :href="url" :download="baseName(file.name)"><AppIcon name="download" small />Download file</a>
      <button type="button" class="main-button" @click="closeDialog">Done</button>
    </template>
  </AppDialog>
</template>
