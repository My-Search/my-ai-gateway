<template>
  <div class="searchable-select" ref="containerRef">
    <div class="searchable-select-input-wrapper">
      <!-- 多选模式：有选中项时显示勾选数量 -->
      <input
        v-if="multiple && selectedCount > 0 && !isOpen"
        type="text"
        class="form-control"
        :value="selectedCountText"
        readonly
        @focus="onFocusMulti"
        style="cursor: pointer;"
      />
      <!-- 单选模式 / 多选无选中 / 多选展开搜索时 -->
      <input
        v-else
        type="text"
        class="form-control"
        :placeholder="multiple && selectedCount > 0 ? t('common.searchMore') : placeholder"
        :value="searchText"
        @input="onSearchInput"
        @focus="isOpen = true"
        @blur="onBlur"
      />
      <span v-if="isOpen" class="dropdown-arrow">▼</span>
    </div>
    <Teleport to="body">
      <ul
        v-if="isOpen && filteredOptions.length"
        ref="dropdownElRef"
        class="searchable-select-dropdown"
        :style="dropdownStyle"
      >
        <li
          v-for="option in filteredOptions"
          :key="option.value"
          :class="{ active: isSelected(option.value), checked: isSelected(option.value) }"
          @mousedown.prevent="onOptionClick(option)"
        >
          <span v-if="multiple" class="checkbox-icon">{{ isSelected(option.value) ? '☑' : '☐' }}</span>
          {{ option.label }}
        </li>
      </ul>
      <div
        v-if="isOpen && !filteredOptions.length"
        ref="dropdownElRef"
        class="searchable-select-empty"
        :style="dropdownStyle"
      >
        {{ filterError ? t('common.filterInvalidRegex') : t('common.noMatch') }}
      </div>
    </Teleport>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, onMounted, onUnmounted, watch, nextTick } from 'vue'
import { useI18n } from '@/composables/useI18n'
import { matchFilter, parseFilter } from '@/utils/filterMatch'

const { t } = useI18n()

interface SelectOption {
  value: number
  label: string
}

const props = withDefaults(defineProps<{
  modelValue: number | number[]
  options: SelectOption[]
  placeholder?: string
  multiple?: boolean
  width?: number
  dropdownWidth?: number
}>(), {
  width: 300,
  dropdownWidth: 400
})

const emit = defineEmits<{
  'update:modelValue': [value: number | number[]]
}>()

const searchText = ref('')
const isOpen = ref(false)
const containerRef = ref<HTMLElement | null>(null)
// 下拉面板 Teleport 到 body 用 fixed 定位：嵌入卡片（overflow:hidden）等容器时
// 不再被祖先裁剪；打开时按输入框实时定位，滚动/窗口缩放跟随。
const dropdownElRef = ref<HTMLElement | null>(null)
const dropdownStyle = ref<Record<string, string>>({})

function positionDropdown() {
  const rect = containerRef.value?.getBoundingClientRect()
  if (!rect) return
  const width = Math.max(props.dropdownWidth, rect.width)
  const style: Record<string, string> = {
    // 水平与输入框左对齐，靠右放不下时往回收，至少留 8px 边距
    left: `${Math.max(8, Math.min(rect.left, window.innerWidth - width - 8))}px`,
    minWidth: `${props.dropdownWidth}px`,
  }
  // 窄屏：与输入框同宽，避免横向溢出视口（可选调用：无 matchMedia 的环境按桌面处理）
  if (window.matchMedia?.('(max-width: 768px)').matches) {
    style.minWidth = `${rect.width}px`
    style.width = `${rect.width}px`
  }
  // 垂直：默认贴在输入框下方；下方放不下且上方更宽敞时翻转到上方
  const height = dropdownElRef.value?.offsetHeight || 300
  const spaceBelow = window.innerHeight - rect.bottom
  const spaceAbove = rect.top
  style.top = spaceBelow < height + 8 && spaceAbove > spaceBelow
    ? `${Math.max(8, rect.top - height - 4)}px`
    : `${rect.bottom + 4}px`
  dropdownStyle.value = style
}

function repositionIfOpen() {
  if (isOpen.value) positionDropdown()
}

watch(isOpen, async (open) => {
  if (!open) return
  positionDropdown()
  await nextTick()
  // 面板渲染后按实际高度修正翻转判断
  positionDropdown()
})

// 多选模式下已选数量
const selectedCount = computed(() => {
  if (!props.multiple) return 0
  return Array.isArray(props.modelValue) ? props.modelValue.length : 0
})

const selectedCountText = computed(() =>
  t('common.selectedCount').replace('{count}', String(selectedCount.value))
)

// 过滤表达式：普通词空格分词 AND，/正则/ 与普通词可混合；编译失败时在下拉里提示
const filterError = computed(() => (searchText.value.trim() ? parseFilter(searchText.value).error : null))

const filteredOptions = computed(() => {
  if (!searchText.value.trim()) return props.options
  return props.options.filter(opt => matchFilter(searchText.value, opt.label))
})

// 过滤结果变化会改变面板高度，渲染后再校正位置
watch(filteredOptions, () => {
  if (isOpen.value) void nextTick(positionDropdown)
})

// 判断选项是否被选中
function isSelected(value: number): boolean {
  if (props.multiple) {
    return Array.isArray(props.modelValue) && props.modelValue.includes(value)
  }
  return props.modelValue === value
}

// 同步外部 modelValue 变化到输入框显示（如父组件重置为 0 时清空）
// immediate: true 确保组件通过 v-if 条件挂载时也能同步初始选中值的显示
watch(() => props.modelValue, (newVal) => {
  if (props.multiple) {
    // 多选模式：清空搜索框
    if (Array.isArray(newVal) && newVal.length === 0) {
      searchText.value = ''
    }
  } else {
    if (newVal === 0) {
      searchText.value = ''
    } else {
      const match = props.options.find(o => o.value === newVal)
      if (match) searchText.value = match.label
    }
  }
}, { immediate: true })

function onSearchInput(e: Event) {
  const target = e.target as HTMLInputElement
  searchText.value = target.value
  isOpen.value = true
}

// 多选模式下点击输入框展开
function onFocusMulti() {
  isOpen.value = true
}

// 选项点击处理
function onOptionClick(option: SelectOption) {
  if (props.multiple) {
    // 多选模式：切换选中状态
    const current = Array.isArray(props.modelValue) ? [...props.modelValue] : []
    const idx = current.indexOf(option.value)
    if (idx >= 0) {
      current.splice(idx, 1)
    } else {
      current.push(option.value)
    }
    emit('update:modelValue', current)
    // 保持下拉打开，不清空搜索
  } else {
    // 单选模式
    emit('update:modelValue', option.value)
    searchText.value = option.label
    isOpen.value = false
  }
}

function onBlur() {
  // Delay to allow click event to fire before closing
  setTimeout(() => {
    isOpen.value = false
  }, 150)
}

function handleClickOutside(e: MouseEvent) {
  const target = e.target as Node
  // Teleport 后面板挂在 body 上，点击选项/滚动条也算组件内部
  if (containerRef.value?.contains(target)) return
  if (dropdownElRef.value?.contains(target)) return
  isOpen.value = false
}

onMounted(() => {
  document.addEventListener('click', handleClickOutside)
  window.addEventListener('resize', repositionIfOpen)
  document.addEventListener('scroll', repositionIfOpen, true)
})

onUnmounted(() => {
  document.removeEventListener('click', handleClickOutside)
  window.removeEventListener('resize', repositionIfOpen)
  document.removeEventListener('scroll', repositionIfOpen, true)
})
</script>

<style scoped>
.searchable-select {
  position: relative;
  display: inline-block;
  width: 100%;
  max-width: 300px;
}

.searchable-select-input-wrapper {
  position: relative;
  display: block;
  width: 100%;
}

.searchable-select-input-wrapper .form-control {
  width: 100%;
}

.dropdown-arrow {
  position: absolute;
  right: 10px;
  top: 50%;
  transform: translateY(-50%);
  font-size: 12px;
  color: var(--text-muted, #888);
  pointer-events: none;
}

/* 面板 Teleport 到 body：fixed 定位由 positionDropdown() 写入内联 left/top/min-width，
   层级盖过 Dialog(10000) 以便未来在弹框内使用时可见，低于 Toast(11000) */
.searchable-select-dropdown {
  position: fixed;
  margin: 0;
  padding: 0;
  list-style: none;
  background: var(--bg-secondary);
  border: 1px solid var(--border-color);
  border-radius: 6px;
  max-height: 300px;
  overflow-y: auto;
  z-index: 10100;
  box-shadow: 0 4px 12px rgba(0, 0, 0, 0.3);
  max-width: calc(100vw - 32px);
}

.searchable-select-dropdown li {
  padding: 8px 12px;
  cursor: pointer;
  font-size: 14px;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
  display: flex;
  align-items: center;
  gap: 8px;
}

.checkbox-icon {
  font-size: 16px;
  line-height: 1;
  flex-shrink: 0;
}

.searchable-select-dropdown li:hover {
  background: var(--bg-hover);
}

.searchable-select-dropdown li.active {
  background: var(--accent-blue);
  color: #fff;
}

.searchable-select-empty {
  position: fixed;
  padding: 12px;
  background: var(--bg-secondary);
  border: 1px solid var(--border-color);
  border-radius: 6px;
  text-align: center;
  color: var(--text-muted, #888);
  font-size: 14px;
  z-index: 10100;
}

/* 窄屏：输入框取消 300px 上限，占满整行便于触控；
   面板宽度由 positionDropdown() 按输入框同宽写入内联样式，此处无需再覆盖 */
@media (max-width: 768px) {
  .searchable-select {
    max-width: 100%;
  }
}
</style>
