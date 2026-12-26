<script setup lang="ts">
import { computed, ref } from 'vue'
import { api, type TestFile } from '../api.ts'
import { useEnv } from '../env.ts'
import { isPicture, shortName } from '../reports.ts'
import { openDialog } from '../ui.ts'
import AppIcon from './AppIcon.vue'
import FileDialog from './FileDialog.vue'

/** Pictures that tests left, small or `large` enough to judge, and the names of other files. `of` says what they belong to, and `runs` tells the runs apart. */
const { files, of, runs = [] } = defineProps<{ files: TestFile[]; of: string; runs?: string[]; large?: boolean }>()
const { env } = useEnv()
const key = (f: TestFile) => `${f.run} ${f.name}`
/** Those that only call themselves a picture. */
const refused = ref(new Set<string>())
const shown = (f: TestFile) => isPicture(f.name) && !refused.value.has(key(f))
const pictures = computed(() => files.filter(shown))
const others = computed(() => files.filter((f) => !shown(f)))
const from = (f: TestFile) => (runs.length < 2 ? '' : f.run === runs[0] ? ', first run' : ', second run')
const called = (f: TestFile) => shortName(f.name, files.filter((o) => o.run === f.run).map((o) => o.name))
const alt = (f: TestFile) => `Picture ${called(f)} of ${of}${from(f)}`
/** Opens the file among the others, in the order in which they are shown. */
function show(file: TestFile) {
  const all = [...pictures.value, ...others.value]
  openDialog(FileDialog, { env: env.value.name, files: all.map((f) => ({ file: f, alt: alt(f) })), at: all.indexOf(file) })
}
</script>

<template>
  <ul v-if="pictures.length" class="flex flex-wrap gap-2" :aria-label="`Pictures of ${of}`">
    <li v-for="f in pictures" :key="key(f)" class="max-w-full">
      <button type="button" class="focus-ring block max-w-full overflow-hidden rounded-lg border border-zinc-200 bg-zinc-100 transition-colors duration-150 hover:border-zinc-400 dark:border-zinc-700 dark:bg-zinc-800 dark:hover:border-zinc-500" :title="`Show ${f.name} larger`" @click="show(f)">
        <img :src="api.reportFileUrl(env.name, f)" :alt="alt(f)" loading="lazy" class="min-w-20 max-w-full object-contain" :class="large ? 'max-h-96 min-h-28' : 'h-28'" @error="refused.add(key(f))">
      </button>
    </li>
  </ul>
  <ul v-if="others.length" class="flex flex-wrap gap-1.5" :aria-label="`Files of ${of}`">
    <li v-for="f in others" :key="key(f)" class="max-w-full">
      <button type="button" class="outline-button h-auto min-h-7 max-w-full py-0.5 text-left whitespace-normal" :title="f.name" @click="show(f)"><AppIcon name="eye" small /><span class="wrap-anywhere">{{ called(f) }}{{ from(f) }}</span></button>
    </li>
  </ul>
</template>
