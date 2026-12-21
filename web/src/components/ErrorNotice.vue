<script setup lang="ts">
import type { ApiError } from '../api.ts'
import { sentence } from '../format.ts'
import AppIcon from './AppIcon.vue'
defineProps<{ error: ApiError; retry?: () => void }>()
</script>

<template>
  <div class="notice bad" role="alert">
    <AppIcon name="alert" />
    <div class="stack tight wrap-any">
      <p class="strong">{{ sentence(error.message) }}</p>
      <ul v-if="error.missing.length"><li v-for="m in error.missing" :key="m"><code>{{ m }}</code></li></ul>
      <p v-if="error.hint">{{ error.hint }}</p>
      <div v-if="retry" style="margin-top: 0.4rem"><button type="button" class="btn" @click="retry">Try again</button></div>
    </div>
  </div>
</template>
