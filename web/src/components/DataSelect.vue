<script setup lang="ts">
import { computed } from 'vue'
import { api } from '../api.ts'
import { useResource } from '../ui.ts'

/** The name of saved data to start with, '' for empty databases. Not there while nothing is saved. */
defineProps<{ id: string }>()
const chosen = defineModel<string>({ required: true })
const saved = useResource(api.savedData)
const ready = computed(() => (saved.data.value ?? []).filter((d) => d.state === 'ready'))
const holds = computed(() => ready.value.find((d) => d.name === chosen.value))
</script>

<template>
  <div v-if="ready.length" class="max-w-sm space-y-1">
    <label :for="id" class="label">Data</label>
    <select :id="id" v-model="chosen" class="select-field" :aria-describedby="`${id}-hint`">
      <option value="">Empty databases</option>
      <option v-for="d in ready" :key="d.name" :value="d.name">{{ d.name }}, saved from {{ d.from }}</option>
    </select>
    <p :id="`${id}-hint`" class="hint">{{ !holds ? 'Migrations fill in the tables.' : `Loads ${holds.dependencies.join(', ')}, then runs newer migrations.${holds.left_out.length ? ` ${holds.left_out.join(', ')} ${holds.left_out.length === 1 ? 'starts' : 'start'} empty.` : ''}` }}</p>
  </div>
</template>
