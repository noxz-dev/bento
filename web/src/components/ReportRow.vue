<script setup lang="ts">
import { computed, useId } from 'vue'
import { useRouter } from 'vue-router'
import type { JobRun, ReportCase } from '../api.ts'
import { took } from '../format.ts'
import { fact, headline, idOf, isFlaky, output, slowerBy, viewQuery } from '../testReport.ts'
import { isPicture } from '../reports.ts'
import AppIcon from './AppIcon.vue'
import CopyButton from './CopyButton.vue'
import ProgramOutput from './ProgramOutput.vue'
import ReportFiles from './ReportFiles.vue'
import StateMark from './StateMark.vue'

/** A test of a report, and below it what the report has about it. `other` is the other run of the verdict. */
const { test, run, env, open, suite, other } = defineProps<{ test: ReportCase; run: JobRun; env: string; open: boolean; suite?: boolean; other?: { id: string; name: string } }>()
defineEmits<{ toggle: [e: MouseEvent] }>()
const router = useRouter()
const id = useId()

const slower = computed(() => slowerBy(test))
const onMain = computed(() => fact(test, test.main, 'on main'))
const inOther = computed(() => other && fact(test, test.other, `in the ${other.name} run`))
/** What the reader of a closed row should know before opening it. */
const tags = computed(() => [
  test.main === 'absent' ? 'New' : undefined,
  test.result === 'failed' && test.main === 'failed' ? onMain.value : undefined,
  isFlaky(test) ? inOther.value : undefined,
].filter((t) => t !== undefined))

const link = (run: string) => ({ name: 'report', params: { env, run }, query: viewQuery({ open: idOf(test) }) })
const address = computed(() => new URL(router.resolve(link(run.id)).href, window.location.href).href)
const files = computed(() => (test.files ?? []).map((name) => ({ run: run.id, name })))
const printed = computed(() => (open ? output(test) : ''))
</script>

<template>
  <li>
    <button type="button" class="row" :class="{ open, failed: test.result === 'failed' }" :aria-expanded="open" :aria-controls="open ? id : undefined" @click="$emit('toggle', $event)">
      <StateMark :state="test.result" bare class="h-5" />
      <span class="min-w-0 flex-1">
        <span class="wrap-anywhere" :class="test.result === 'failed' && 'font-medium'">{{ test.name }}</span>
        <template v-for="t in tags" :key="t">{{ ' ' }}<span class="tag">{{ t }}</span></template>
        <span v-if="suite && test.class" class="hint block wrap-anywhere">{{ test.class }}</span>
        <span v-if="!open && test.result === 'failed'" class="quiet mt-0.5 block truncate font-mono text-xs empty:hidden">{{ headline(test) }}</span>
      </span>
      <span class="flex flex-wrap justify-end gap-x-2.5 text-xs leading-5 tabular-nums">
        <span v-if="slower !== undefined" class="font-medium whitespace-nowrap text-warn-ink">{{ took(slower) }} slower</span>
        <span v-if="test.seconds !== undefined" class="quiet min-w-12 text-right whitespace-nowrap">{{ took(test.seconds) }}</span>
      </span>
    </button>
    <div v-if="open" :id="id" class="space-y-3 pr-3.5 pb-3.5 pl-9">
      <ul v-if="onMain || inOther || test.entries" class="quiet flex flex-wrap gap-x-4 gap-y-0.5 text-xs">
        <li v-if="onMain">{{ onMain }}<template v-if="test.main_seconds !== undefined">, in {{ took(test.main_seconds) }}</template></li>
        <li v-if="inOther && other"><RouterLink v-if="test.other !== 'absent'" class="link" :to="link(other.id)">{{ inOther }}</RouterLink><template v-else>{{ inOther }}</template></li>
        <li v-if="test.entries">The report has this name {{ test.entries }} times. The worst result counts.</li>
      </ul>
      <div class="space-y-3" :class="printed && files.some((f) => isPicture(f.name)) && 'lg:grid lg:grid-cols-2 lg:gap-x-4'">
        <ProgramOutput :text="printed" tall class="long max-w-5xl min-w-0" />
        <div v-if="files.length" class="min-w-0 space-y-1 pt-1"><p class="text-xs text-zinc-600 dark:text-zinc-300">Files of this test</p><ReportFiles :files="files" :of="`the test “${test.name}”`" large /></div>
      </div>
      <p v-if="!printed && !files.length && test.result === 'failed'" class="hint">The report does not say why. The log may.</p>
      <div class="-ml-1.5 flex flex-wrap items-center gap-x-1">
        <CopyButton v-if="printed" :text="printed">Copy message</CopyButton>
        <CopyButton :text="address" otherwise="Copy the address of this page instead">Copy link<span class="sr-only"> to this test</span></CopyButton>
        <RouterLink v-if="run.log_ref" class="quiet-button" :to="{ name: 'logs', params: { env }, query: { component: run.component, instance: run.log_ref } }"><AppIcon name="history" small />Log of this run</RouterLink>
      </div>
    </div>
  </li>
</template>

<style scoped>
@reference '../style.css';
.row {
  @apply focus-ring flex w-full items-start gap-2.5 px-3.5 py-1 text-left -outline-offset-2 hover:bg-zinc-50 focus-visible:ring-inset dark:hover:bg-zinc-800/60 pointer-coarse:min-h-10 pointer-coarse:py-2.5 scroll-mt-28;
}
.long :deep(pre) { max-height: 36rem; }
.failed, .open { @apply py-2; }
</style>
