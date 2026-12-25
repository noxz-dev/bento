<script setup lang="ts">
import { computed, onMounted, useTemplateRef } from 'vue'
import type { ChangeResult } from '../api.ts'
import { bytes, person, sentence } from '../format.ts'
import AppIcon from './AppIcon.vue'

const props = defineProps<{ result: ChangeResult; lost?: string[]; danger?: boolean; belowForm?: boolean }>()
const plan = computed(() => props.result.plan)
// A form can fill the dialog, so the plan it opens comes into view.
const el = useTemplateRef('el')
onMounted(() => { if (props.belowForm) el.value!.scrollIntoView({ block: 'nearest' }) })
// Whoever deletes data hears whose work goes with it.
const hits = computed(() => (props.danger || plan.value.destructive) ? props.result.others.map((o) => person(o)) : [])
const nothing = computed(() => !props.result.changed && !plan.value.actions.length)
const stepNames: Record<string, string> = {
  resolve: 'Resolve', place: 'Place', provision: 'Provision', render: 'Render', migrate: 'Migrate',
  bootstrap: 'Bootstrap', start: 'Start', seed: 'Seed', expose: 'Expose', report: 'Report', teardown: 'Tear down',
}
</script>

<template>
  <div ref="el" class="space-y-3 text-ui">
    <div v-if="plan.data_effect || lost?.length" class="notice notice-bad">
      <AppIcon name="alert" />
      <div class="min-w-0 space-y-1 wrap-anywhere">
        <p class="font-medium">{{ plan.data_effect || 'This is lost' }}</p>
        <ul v-if="lost?.length" class="list-disc pl-4"><li v-for="l in lost" :key="l">{{ l }}</li></ul>
      </div>
    </div>
    <p v-if="hits.length" class="notice notice-warn"><AppIcon name="user" /><span class="min-w-0 wrap-anywhere">It also has work of {{ hits.join(', ') }}.</span></p>
    <div v-for="p in plan.problems" :key="p.reason + p.component" class="notice notice-warn">
      <AppIcon name="alert" />
      <div class="min-w-0 wrap-anywhere">
        <p><span class="font-medium">{{ p.component ? `${p.component}: ` : '' }}</span>{{ p.component ? p.message : sentence(p.message) }}</p>
        <ul v-if="p.missing?.length"><li v-for="m in p.missing" :key="m"><code class="code">{{ m }}</code></li></ul>
      </div>
    </div>
    <p v-if="nothing" class="notice">Nothing to change. The environment already looks like this.</p>
    <div v-else>
      <h3 class="label mb-1.5">Plan</h3>
      <ol class="card divided">
        <li v-for="(a, i) in plan.actions" :key="i" class="grid grid-cols-[5.5rem_minmax(0,1fr)] gap-2 px-3 py-1.5">
          <span class="quiet">{{ stepNames[a.step] ?? a.step }}</span>
          <span class="wrap-anywhere"><span v-if="a.component" class="font-medium">{{ a.component }}</span> {{ a.description }} <span v-if="a.destructive" class="tag bg-bad-tint text-bad-ink dark:bg-bad-tint dark:text-bad-ink">Deletes data</span></span>
        </li>
      </ol>
    </div>
    <dl v-if="!nothing" class="grid grid-cols-[max-content_minmax(0,1fr)] gap-x-4 gap-y-1 px-3">
      <template v-if="plan.recreates.length"><dt class="quiet">Recreates</dt><dd class="wrap-anywhere">{{ plan.recreates.join(', ') }}</dd></template>
      <template v-if="plan.memory_bytes"><dt class="quiet">Memory after</dt><dd>{{ bytes(plan.memory_bytes) }} reserved</dd></template>
    </dl>
    <details v-if="plan.notes.length" class="px-3">
      <summary class="focus-ring rounded font-medium">{{ plan.notes.length === 1 ? '1 note' : `${plan.notes.length} notes` }} on access and limits</summary>
      <ul class="mt-1.5 list-disc space-y-0.5 pl-4"><li v-for="n in plan.notes" :key="n">{{ n }}</li></ul>
    </details>
  </div>
</template>
