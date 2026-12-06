<template>
  <span
    class="fav-avatar"
    :class="`fav-avatar--${state}`"
    :style="state === 'failed'
      ? { background: gradient, width: size + 'px', height: size + 'px' }
      : { width: size + 'px', height: size + 'px' }"
  >
    <span v-if="state === 'failed'" class="fav-avatar-letter">{{ letter }}</span>
    <span
      v-else-if="state === 'loading'"
      class="fav-avatar-spinner"
      :style="{ width: spinnerSize + 'px', height: spinnerSize + 'px' }"
    ></span>
    <img
      v-if="state !== 'failed'"
      class="fav-avatar-img"
      :src="src"
      alt=""
      loading="lazy"
      @load="state = 'loaded'"
      @error="state = 'failed'"
    />
  </span>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'

const props = withDefaults(defineProps<{
  channelId: number
  name: string
  size?: number
}>(), { size: 30 })

const letter = computed(() => (props.name || '?').charAt(0).toUpperCase())

/* 字母兜底底色：与模型列表同一套配色算法 */
const iconPalette = [
  'linear-gradient(135deg, #58a6ff, #1a5fb4)',
  'linear-gradient(135deg, #98c379, #3b6e22)',
  'linear-gradient(135deg, #e5c07b, #b8860b)',
  'linear-gradient(135deg, #c678dd, #7c3a9e)',
  'linear-gradient(135deg, #56b6c2, #1a7a8a)',
  'linear-gradient(135deg, #e06c75, #b33b3b)',
  'linear-gradient(135deg, #d4a0f0, #8b5cf6)',
  'linear-gradient(135deg, #7ee787, #2d7d46)',
]

function iconGradient(name: string): string {
  let hash = 0
  for (let i = 0; i < name.length; i++) {
    hash = ((hash << 5) - hash) + name.charCodeAt(i)
    hash |= 0
  }
  return iconPalette[Math.abs(hash) % iconPalette.length]
}

const gradient = computed(() => iconGradient(props.name))

/* 三态：loading 只显示转圈占位；loaded 白底展示 favicon；failed 才回退首字
   与花色底色。所有状态都有底色，图片未解码完成前不会露出透明空洞。 */
const state = ref<'loading' | 'loaded' | 'failed'>('loading')
const spinnerSize = computed(() => (props.size >= 28 ? 12 : 10))

watch(() => props.channelId, () => {
  state.value = 'loading'
})

/* img 无法携带 Authorization 头，走后端 AdminAuth 支持的 ?token= 查询参数鉴权；
   无 token 时依赖 withCredentials 的 session cookie。v 是抓取策略版本号，
   策略升级（不再降级到根域图标）后作废浏览器里 max-age 一天旧图缓存 */
const src = computed(() => {
  const base = `/admin/api/channels/${props.channelId}/favicon`
  const params = ['v=2']
  const token = localStorage.getItem('admin_token')
  if (token) params.push(`token=${encodeURIComponent(token)}`)
  return `${base}?${params.join('&')}`
})
</script>

<style scoped>
.fav-avatar {
  position: relative;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  border-radius: 9px;
  font-size: 12.5px;
  font-weight: 700;
  color: #fff;
  flex-shrink: 0;
  box-shadow: inset 0 0 0 1px rgba(255, 255, 255, 0.16);
  overflow: hidden;
}

.fav-avatar--loading {
  background: var(--bg-sunken, rgba(148, 163, 184, 0.16));
}

.fav-avatar--loaded {
  background: #fff;
}

.fav-avatar-letter {
  line-height: 1;
}

.fav-avatar-spinner {
  display: inline-block;
  border: 1.5px solid color-mix(in srgb, var(--text-muted) 35%, transparent);
  border-top-color: var(--text-secondary, #8b949e);
  border-radius: 50%;
  animation: fav-spin 0.8s linear infinite;
}

.fav-avatar-img {
  position: absolute;
  inset: 0;
  width: 100%;
  height: 100%;
  object-fit: contain;
  padding: 4px;
  opacity: 0;
  transition: opacity 0.15s ease;
}

.fav-avatar--loaded .fav-avatar-img {
  opacity: 1;
}

@keyframes fav-spin {
  to { transform: rotate(360deg); }
}
</style>
