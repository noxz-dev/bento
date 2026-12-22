<script setup lang="ts">
import { computed } from 'vue'
import type { CatalogView } from '../api.ts'
import { newTarget, targetOptions, type Target } from '../targets.ts'
import AppIcon from './AppIcon.vue'

const { catalog, errors, allowed } = defineProps<{
  catalog: CatalogView
  errors: Record<number, string>
  /** Limits the components offered; repositories need every one of theirs. */
  allowed?: (component: string) => boolean
}>()
const rows = defineModel<Target[]>({ required: true })
const options = computed(() => {
  const all = targetOptions(catalog)
  const ok = allowed ?? (() => true)
  return {
    repositories: all.repositories.filter((r) => r.components.every(ok)),
    components: all.components.filter((c) => ok(c.name)),
  }
})
function note(row: Target): string {
  const covered = options.value.repositories.find((r) => r.value === row.what)?.components ?? []
  return errors[row.id] ?? (covered.length > 1 ? `Covers ${covered.join(', ')}.` : '')
}
</script>

<template>
  <div class="space-y-2.5">
    <fieldset v-for="(row, i) in rows" :key="row.id" class="grid min-w-0 grid-cols-[minmax(0,1fr)_auto] items-end gap-x-2 gap-y-1 sm:grid-cols-[minmax(0,1fr)_minmax(0,1.3fr)_auto]">
      <legend class="sr-only">Branch {{ i + 1 }}</legend>
      <div class="col-span-full space-y-1 sm:col-span-1">
        <label :for="`what-${row.id}`" class="label">Repository or component</label>
        <select :id="`what-${row.id}`" v-model="row.what" class="select-field" :aria-invalid="row.id in errors && !row.what" :aria-describedby="`err-${row.id}`">
          <option value="" disabled>Choose one</option>
          <optgroup v-if="options.repositories.length" label="Repositories">
            <option v-for="r in options.repositories" :key="r.value" :value="r.value">{{ r.repo }}</option>
          </optgroup>
          <optgroup label="Single components">
            <option v-for="c in options.components" :key="c.value" :value="c.value">{{ c.name }}</option>
          </optgroup>
        </select>
      </div>
      <div class="min-w-0 space-y-1">
        <label :for="`ref-${row.id}`" class="label">{{ row.what.startsWith('component:') ? 'Branch or full commit' : 'Branch' }}</label>
        <input :id="`ref-${row.id}`" v-model="row.ref" class="field" autocomplete="off" autocapitalize="none" spellcheck="false" placeholder="feature/checkout-v2" :aria-invalid="row.id in errors && !!row.what" :aria-describedby="`err-${row.id}`">
      </div>
      <button v-if="rows.length > 1" type="button" class="icon-button mb-1 size-7" :aria-label="`Remove branch ${i + 1}`" title="Remove" @click="rows = rows.filter((r) => r !== row)"><AppIcon name="close" small /></button>
      <p :id="`err-${row.id}`" class="col-span-full empty:hidden" :class="errors[row.id] ? 'mistake' : 'hint'">{{ note(row) }}</p>
    </fieldset>
    <button type="button" class="quiet-button -ml-1.5" @click="rows = [...rows, newTarget()]"><AppIcon name="plus" small />Add another branch</button>
  </div>
</template>
