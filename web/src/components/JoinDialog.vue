<script setup lang="ts">
import { computed, nextTick, ref } from 'vue'
import { useRouter } from 'vue-router'
import type { CatalogView } from '../api.ts'
import { closeDialog } from '../ui.ts'
import AppDialog from './AppDialog.vue'

/** Asks for a pull request and leads to the page where a suggested join is confirmed. */
const { env, catalog } = defineProps<{ env: string; catalog: CatalogView }>()
const router = useRouter()
const repos = computed(() => [...new Set(Object.values(catalog.components).filter((d) => d.scope !== 'shared' && d.repository).map((d) => d.repository))].sort())
const repo = ref(repos.value[0] ?? '')
const number = ref<number | ''>('')
const wrong = ref('')
function go() {
  wrong.value = Number.isInteger(number.value) && Number(number.value) > 0 ? '' : 'Enter the number of the pull request, such as 412.'
  if (wrong.value) return void nextTick(() => document.getElementById('j-number')?.focus())
  closeDialog()
  void router.push({ path: '/join', query: { env, repo: repo.value, number: String(number.value) } })
}
</script>

<template>
  <AppDialog :title="`Add a pull request to ${env}`">
    <form id="join" class="grid grid-cols-[minmax(0,1fr)_7rem] gap-x-2 gap-y-1" novalidate @submit.prevent="go">
      <div class="space-y-1"><label for="j-repo" class="label">Repository</label><select id="j-repo" v-model="repo" class="select-field"><option v-for="r in repos" :key="r">{{ r }}</option></select></div>
      <div class="space-y-1"><label for="j-number" class="label">Number</label><input id="j-number" v-model.number="number" class="field" type="number" min="1" inputmode="numeric" autocomplete="off" placeholder="412" :aria-invalid="!!wrong" aria-describedby="j-number-e"></div>
      <p id="j-number-e" class="mistake col-span-full">{{ wrong }}</p>
    </form>
    <p class="hint">The next page shows what would change. A tag <code class="code">[env:{{ env }}]</code> in the title of the pull request does the same.</p>
    <template #footer>
      <button type="button" class="outline-button-large" @click="closeDialog">Cancel</button>
      <button form="join" class="main-button">Continue</button>
    </template>
  </AppDialog>
</template>
