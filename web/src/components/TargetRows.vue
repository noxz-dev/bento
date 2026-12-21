<script setup lang="ts">
import { computed } from 'vue'
import type { CatalogView } from '../api.ts'
import { newTarget, targetOptions, type Target } from '../targets.ts'
import AppIcon from './AppIcon.vue'

const { catalog, allowed } = defineProps<{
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
const covers = (what: string) => options.value.repositories.find((r) => r.value === what)?.components
</script>

<template>
  <div class="stack">
    <fieldset v-for="(row, i) in rows" :key="row.id">
      <legend class="sr-only">Branch {{ i + 1 }}</legend>
      <div class="field">
        <label :for="`what-${row.id}`">Repository or component</label>
        <select :id="`what-${row.id}`" v-model="row.what" class="input" :aria-invalid="row.id in errors && !row.what" :aria-describedby="`err-${row.id}`">
          <option value="" disabled>Choose one</option>
          <optgroup v-if="options.repositories.length" label="Repositories">
            <option v-for="r in options.repositories" :key="r.value" :value="r.value">{{ r.repo }}</option>
          </optgroup>
          <optgroup label="Single components">
            <option v-for="c in options.components" :key="c.value" :value="c.value">{{ c.name }}</option>
          </optgroup>
        </select>
      </div>
      <div class="field">
        <label :for="`ref-${row.id}`">{{ row.what.startsWith('component:') ? 'Branch or full commit' : 'Branch' }}</label>
        <input :id="`ref-${row.id}`" v-model="row.ref" class="input" autocomplete="off" autocapitalize="none" spellcheck="false" placeholder="feature/checkout-v2" :aria-invalid="row.id in errors && !!row.what" :aria-describedby="`err-${row.id}`" />
      </div>
      <button v-if="rows.length > 1" type="button" class="btn quiet icon" :aria-label="`Remove branch ${i + 1}`" @click="rows = rows.filter((r) => r !== row)"><AppIcon name="close" /></button>
      <p :id="`err-${row.id}`" class="note" :class="errors[row.id] ? 'error' : 'hint'">
        {{ errors[row.id] ?? ((covers(row.what)?.length ?? 0) > 1 ? `Covers ${covers(row.what)!.join(', ')}.` : '') }}
      </p>
    </fieldset>
    <div><button type="button" class="btn" @click="rows = [...rows, newTarget()]"><AppIcon name="plus" />Add another branch</button></div>
  </div>
</template>

<style scoped>
fieldset { display: grid; grid-template-columns: minmax(0, 1fr) minmax(0, 1.3fr) auto; align-items: end; gap: 0.25rem 0.5rem; margin: 0; padding: 0; border: 0; min-width: 0; }
.note { grid-column: 1 / -1; }
.note:empty { display: none; }
@media (max-width: 30rem) {
  fieldset { grid-template-columns: minmax(0, 1fr) auto; }
  .field:first-of-type { grid-column: 1 / -1; }
}
</style>
