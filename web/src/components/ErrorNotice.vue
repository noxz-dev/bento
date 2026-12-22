<script setup lang="ts">
import type { ApiError } from '../api.ts'
import { sentence } from '../format.ts'
import AppIcon from './AppIcon.vue'
import ProgramOutput from './ProgramOutput.vue'
defineProps<{ error: ApiError; retry?: () => void }>()
</script>

<template>
  <div class="notice notice-bad" role="alert">
    <AppIcon name="alert" />
    <div class="min-w-0 flex-1 space-y-1 wrap-anywhere">
      <p class="font-medium">{{ error.component ? `${error.component}: ${error.message}` : sentence(error.message) }}</p>
      <ProgramOutput :text="error.output" />
      <ul v-if="error.missing.length"><li v-for="m in error.missing" :key="m"><code class="code">{{ m }}</code></li></ul>
      <p v-if="error.hint" class="text-zinc-600 dark:text-zinc-300">{{ error.hint }}</p>
    </div>
    <button v-if="retry" type="button" class="outline-button" @click="retry">Try again</button>
  </div>
</template>
