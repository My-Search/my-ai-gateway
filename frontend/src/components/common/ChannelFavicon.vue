<template>
  <span class="fav-avatar" :style="{ background: loaded ? '#fff' : gradient, width: size + 'px', height: size + 'px' }">
    <span v-if="!loaded" class="fav-avatar-letter">{{ letter }}</span>
    <img
      v-if="!failed"
      class="fav-avatar-img"
      :src="src"
      alt=""
      loading="lazy"
      @load="loaded = true"
      @error="failed = true"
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

/* 抓取期间与失败时展示字母与花色底色（img 未加载完成不绘制内容，透明区不会
   遮挡字母）；加载成功后底色换白并移除字母，favicon 在白底上展示原貌 */
const loaded = ref(false)
const failed = ref(false)

watch(() => props.channelId, () => {
  loaded.value = false
  failed.value = false
})

/* img 无法携带 Authorization 头，走后端 AdminAuth 支持的 ?token= 查询参数鉴权；
   无 token 时依赖 withCredentials 的 session cookie */
const src = computed(() => {
  const base = `/admin/api/channels/${props.channelId}/favicon`
  const token = localStorage.getItem('admin_token')
  return token ? `${base}?token=${encodeURIComponent(token)}` : base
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

.fav-avatar-letter {
  line-height: 1;
}

.fav-avatar-img {
  position: absolute;
  inset: 0;
  width: 100%;
  height: 100%;
  object-fit: contain;
  padding: 4px;
}
</style>
