<script setup lang="ts">
import { computed, onMounted, useTemplateRef } from 'vue'
import type { ChangeResult } from '../api.ts'
import { bytes, sentence } from '../format.ts'
import AppIcon from './AppIcon.vue'

const props = defineProps<{ result: ChangeResult; lost?: string[] }>()
const plan = computed(() => props.result.plan)
// The plan opens below a form that can fill the dialog.
const el = useTemplateRef('el')
onMounted(() => el.value!.scrollIntoView({ block: 'nearest' }))
const nothing = computed(() => !props.result.changed && !plan.value.actions.length)
const stepNames: Record<string, string> = {
  resolve: 'Resolve', place: 'Place', provision: 'Provision', render: 'Render', migrate: 'Migrate',
  bootstrap: 'Bootstrap', start: 'Start', seed: 'Seed', expose: 'Expose', report: 'Report', teardown: 'Tear down',
}
</script>

<template>
  <div ref="el" class="stack">
    <div v-if="plan.data_effect || lost?.length" class="notice bad">
      <AppIcon name="alert" />
      <div class="stack tight wrap-any">
        <p class="strong">{{ plan.data_effect || 'This is lost' }}</p>
        <ul v-if="lost?.length" class="lost"><li v-for="l in lost" :key="l">{{ l }}</li></ul>
      </div>
    </div>
    <div v-for="p in plan.problems" :key="p.reason + p.component" class="notice warn">
      <AppIcon name="alert" />
      <div class="wrap-any">
        <p><span class="strong">{{ p.component ? `${p.component}: ` : '' }}</span>{{ p.component ? p.message : sentence(p.message) }}</p>
        <ul v-if="p.missing?.length"><li v-for="m in p.missing" :key="m"><code>{{ m }}</code></li></ul>
      </div>
    </div>
    <p v-if="nothing">Nothing to change. The environment already looks like this.</p>
    <div v-else>
      <h3>Plan</h3>
      <ol class="actions">
        <li v-for="(a, i) in plan.actions" :key="i">
          <span class="secondary">{{ stepNames[a.step] ?? a.step }}</span>
          <span class="wrap-any"><b v-if="a.component">{{ a.component }}</b> {{ a.description }} <span v-if="a.destructive" class="tag bad">Deletes data</span></span>
        </li>
      </ol>
    </div>
    <dl v-if="!nothing" class="facts">
      <template v-if="plan.recreates.length"><dt>Recreates</dt><dd>{{ plan.recreates.join(', ') }}</dd></template>
      <template v-if="plan.memory_bytes"><dt>Memory after</dt><dd>{{ bytes(plan.memory_bytes) }} reserved</dd></template>
    </dl>
    <details v-if="plan.notes.length">
      <summary>{{ plan.notes.length === 1 ? '1 note' : `${plan.notes.length} notes` }} on access and limits</summary>
      <ul class="notes"><li v-for="n in plan.notes" :key="n">{{ n }}</li></ul>
    </details>
  </div>
</template>

<style scoped>
.actions { margin-top: 0.35rem; border-radius: var(--radius-control); background: var(--color-bg-sunken); padding: 0.35rem 0.75rem; }
.actions li { display: grid; grid-template-columns: 5.5rem minmax(0, 1fr); gap: 0.5rem; padding: 0.25rem 0; }
b { font-weight: 650; }
.lost, .notes { list-style: disc; padding-inline-start: 1.1rem; }
.notes { margin-top: 0.35rem; }
</style>
