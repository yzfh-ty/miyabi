import { renderToStaticMarkup } from 'react-dom/server'
import { beforeEach, expect, test, vi } from 'vitest'
import { CloudOrganizeSection } from '@/features/settings/cloud-organize-section'
const fixture = vi.hoisted(() => ({
  tasks: [] as {
    task_id: number
    organize_target_id: string
    code: string
    status: string
    phase: string
    progress: number
  }[]
}))
vi.mock('@/api/pan', () => ({ usePanAccounts: () => ({ data: [] }) }))
vi.mock('@tanstack/react-query', () => ({
  useQuery: ({ queryKey }: { queryKey: string[] }) => ({
    data: queryKey[0] === 'organize-activity' ? { tasks: fixture.tasks } : undefined
  }),
  useMutation: () => ({ mutate: vi.fn(), isPending: false })
}))
vi.mock('sonner', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))
beforeEach(() => { fixture.tasks = [] })
test('cloud organize is explicit and does not promise library scraping', () => {
  const html = renderToStaticMarkup(<CloudOrganizeSection />)
  expect(html).toContain('115 下载后整理（独立模式）')
  expect(html).toContain('不入库、不刮削、不生成 STRM')
  expect(html).toContain('同名冲突')
})

test.each([
  ['failed', 'downloading', '失败', 20],
  ['failed', 'organizing', '失败', 100],
  ['cancelled', 'downloading', '已取消', 20],
  ['cancelled', 'organizing', '已取消', 100],
  ['running', 'organizing', '待整理', 100],
  ['done', 'organized', '已整理', 100]
])('organizer status %s overrides an obsolete phase %s', (status, phase, label, progress) => {
  fixture.tasks = [{
    task_id: 1,
    organize_target_id: '20',
    code: 'ABP-001',
    status: String(status),
    phase: String(phase),
    progress: Number(progress)
  }]
  const html = renderToStaticMarkup(<CloudOrganizeSection />)
  expect(html).toContain(`ABP-001 · ${label} · ${progress}%`)
})
