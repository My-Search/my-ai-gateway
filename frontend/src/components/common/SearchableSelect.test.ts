import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import SearchableSelect from './SearchableSelect.vue'

/**
 * 下拉面板 Teleport 到 body 用 fixed 定位：面板不再被卡片 overflow:hidden 裁剪，
 * 打开时按输入框位置写入内联 left/top，点击面板不算组件外部。
 */

const options = [
  { value: 1, label: 'freellmapi' },
  { value: 2, label: 'openai' },
  { value: 3, label: 'anthropic' },
]

let wrapper: VueWrapper<any> | null = null

beforeEach(() => {
  setActivePinia(createPinia())
  // jsdom 没有 matchMedia：positionDropdown 用它判断窄屏
  Object.defineProperty(window, 'matchMedia', {
    writable: true,
    configurable: true,
    value: vi.fn().mockReturnValue({ matches: false }),
  })
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  document.body.innerHTML = ''
})

function mountSelect(extraProps: Record<string, unknown> = {}) {
  wrapper = mount(SearchableSelect, {
    props: { modelValue: [] as number[], options, multiple: true, ...extraProps },
    attachTo: document.body,
  })
  return wrapper
}

async function open() {
  const input = wrapper!.find('input')
  await input.trigger('focus')
  await wrapper!.vm.$nextTick()
  await wrapper!.vm.$nextTick() // 面板渲染后再走一次定位修正
}

describe('SearchableSelect', () => {
  it('打开后面板挂到 body 上（Teleport），fixed 定位内联样式已写入', async () => {
    wrapper = mountSelect({ dropdownWidth: 360 })
    await open()

    const dropdown = document.body.querySelector('.searchable-select-dropdown') as HTMLElement
    expect(dropdown).toBeTruthy()
    // Teleport 后面板是 body 的直接子元素，不再嵌在组件容器里（避免被卡片裁剪）
    expect(wrapper!.find('.searchable-select-dropdown').exists()).toBe(false)
    expect(dropdown.parentElement).toBe(document.body)
    // position: fixed 由组件样式提供（vitest 不加载 scoped CSS），定位内联样式由 positionDropdown 写入
    expect(dropdown.style.left).toContain('px')
    expect(dropdown.style.top).toContain('px')
    expect(dropdown.style.minWidth).toBe('360px')
  })

  it('点击选项更新多选值且面板保持打开；选项不算点击外部', async () => {
    wrapper = mountSelect()
    await open()

    const items = document.body.querySelectorAll('.searchable-select-dropdown li')
    expect(items.length).toBe(3)
    items[0].dispatchEvent(new MouseEvent('mousedown', { bubbles: true, cancelable: true }))
    await wrapper!.vm.$nextTick()

    expect(wrapper!.emitted('update:modelValue')![0]).toEqual([[1]])
    // 面板仍在：多选选择后不关闭
    expect(document.body.querySelector('.searchable-select-dropdown')).toBeTruthy()
  })

  it('点击组件外关闭面板并清理 Teleport 节点', async () => {
    wrapper = mountSelect()
    await open()
    expect(document.body.querySelector('.searchable-select-dropdown')).toBeTruthy()

    document.body.dispatchEvent(new MouseEvent('click', { bubbles: true }))
    await wrapper!.vm.$nextTick()
    expect(document.body.querySelector('.searchable-select-dropdown')).toBeNull()
  })

  it('过滤无命中时空态提示同样 Teleport 到 body', async () => {
    wrapper = mountSelect()
    await open()

    const input = wrapper!.find('input')
    await input.setValue('zzz-no-match')
    await wrapper!.vm.$nextTick()

    const empty = document.body.querySelector('.searchable-select-empty') as HTMLElement
    expect(empty).toBeTruthy()
    expect(empty.parentElement).toBe(document.body)
    expect(empty.style.left).toContain('px')
  })
})
