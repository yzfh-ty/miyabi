import { renderToStaticMarkup } from 'react-dom/server'
import { expect, test, vi } from 'vitest'

import { ApiError } from '@/api/client'
import { CategoryFilters } from '@/features/discover/category-filters'

vi.mock('@/features/discover/use-category-taxonomy', () => ({
  useCategoryTaxonomy: () => ({
    taxonomy: {
      isLoading: false,
      isError: true,
      isFetching: false,
      error: new ApiError('JavDB 返回了错误：請登錄帳號', 502),
      refetch: vi.fn()
    },
    mainOptions: [],
    categories: [],
    selectedCategory: undefined
  })
}))

test('keeps the zone label readable and exposes the classification error', () => {
  const html = renderToStaticMarkup(
    <CategoryFilters
      category={{ zone: 'censored', categoryID: '', tagID: '', main: '' }}
      updateCategory={() => {}}
    />
  )
  expect(html).toContain('有码')
  expect(html).not.toContain('>censored<')
  expect(html).toContain('分类加载失败')
  expect(html).toContain('請登錄帳號')
})
