import { renderToStaticMarkup } from 'react-dom/server'
import { expect, test, vi } from 'vitest'
import { CloudOrganizeSection } from '@/features/settings/cloud-organize-section'
vi.mock('@/api/pan', () => ({ usePanAccounts: () => ({ data: [] }) }))
vi.mock('@tanstack/react-query', () => ({
  useQuery: () => ({ data: undefined }),
  useMutation: () => ({ mutate: vi.fn(), isPending: false })
}))
vi.mock('sonner', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))
test('cloud organize is explicit and does not promise library scraping', () => {
  const html = renderToStaticMarkup(<CloudOrganizeSection />)
  expect(html).toContain('115 下载后整理（独立模式）')
  expect(html).toContain('不入库、不刮削、不生成 STRM')
  expect(html).toContain('同名冲突')
})
