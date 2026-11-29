import { MutationObserver, QueryClient, QueryObserver, useMutation, useQueryClient } from '@tanstack/react-query'
import { renderToStaticMarkup } from 'react-dom/server'
import { beforeEach, expect, onTestFinished, test, vi } from 'vitest'

import { apiGet } from '@/api/client'
import { sourcesKey, useSaveSources, type StorageSource } from '@/api/sources'

const pendingKey = ['library', 'pending'] as const
const failedKey = ['library', 'scrape-failed'] as const

// Exercise the hook's actual mutation options through React Query's observer,
// matching the existing settings-cache tests without a browser or extra runtime.
vi.mock('@tanstack/react-query', async importOriginal => ({
  ...(await importOriginal<typeof import('@tanstack/react-query')>()),
  useMutation: vi.fn(),
  useQueryClient: vi.fn()
}))

beforeEach(() => {
  vi.clearAllMocks()
  vi.stubGlobal('window', { location: { origin: 'http://localhost' } })
})

async function sourceSettingsFixture(rejectSave = false) {
  const client = new QueryClient({
    defaultOptions: {
      queries: { retry: false, staleTime: Infinity, gcTime: Infinity },
      mutations: { retry: false }
    }
  })
  let saved: StorageSource[] = [{
    id: 'cloud', kind: '115', name: 'Cloud', enabled: true,
    config: { account_id: 'fixture-account', scrape_enabled: 'true' }
  }]
  let pending = 7
  let failed = 2
  const fetch = vi.fn<typeof globalThis.fetch>().mockImplementation(async (input, init) => {
    const path = new URL(String(input), 'http://localhost').pathname
    if (path === '/api/settings/sources') {
      if (init?.method === 'PUT') {
        if (rejectSave) return Response.json({ error: '存储源保存失败' }, { status: 400 })
        saved = JSON.parse(String(init.body)) as StorageSource[]
        pending = 0
        failed = 0
      }
      return Response.json(saved)
    }
    if (path === '/api/library/pending') return Response.json({ count: pending })
    if (path === '/api/library/scrape-failed') return Response.json({ count: failed })
    throw new Error(`Unexpected request: ${path}`)
  })
  vi.stubGlobal('fetch', fetch)
  await client.fetchQuery({
    queryKey: sourcesKey,
    queryFn: () => apiGet<StorageSource[]>('/api/settings/sources')
  })
  await client.fetchQuery({
    queryKey: pendingKey,
    queryFn: () => apiGet<{ count: number }>('/api/library/pending')
  })
  await client.fetchQuery({
    queryKey: failedKey,
    queryFn: () => apiGet<{ count: number }>('/api/library/scrape-failed')
  })
  vi.mocked(useQueryClient).mockReturnValue(client)
  function SourceSave() {
    useSaveSources()
    return null
  }
  renderToStaticMarkup(<SourceSave />)
  const options = vi.mocked(useMutation).mock.calls.at(-1)![0]
  const mutation = new MutationObserver(client, options)
  onTestFinished(() => client.clear())
  const next = saved.map(source => ({
    ...source, config: { ...source.config, scrape_enabled: 'false' }
  }))
  return { client, save: (next: StorageSource[]) => mutation.mutate(next), next, fetch }
}

test('refreshes inactive scrape counts before returning from a source save', async () => {
  const { client, save, next } = await sourceSettingsFixture()
  expect(client.getQueryCache().find({ queryKey: pendingKey })?.getObserversCount()).toBe(0)
  await save(next)
  expect(client.getQueryData(sourcesKey)).toEqual(next)
  expect(client.getQueryData(pendingKey)).toEqual({ count: 0 })
  expect(client.getQueryData(failedKey)).toEqual({ count: 0 })

  // Re-entering the data page sees the new values immediately, even before
  // its observers can schedule a request.
  const observer = new QueryObserver(client, { queryKey: pendingKey })
  expect(observer.getCurrentResult().data).toEqual({ count: 0 })
  expect(await apiGet<StorageSource[]>('/api/settings/sources')).toEqual(next)
})

test('refreshes visible scrape statistics after disabling a source', async () => {
  const { client, save, next } = await sourceSettingsFixture()
  const observers = [pendingKey, failedKey].map(queryKey => new QueryObserver(client, {
    queryKey,
    queryFn: () => apiGet<{ count: number }>(
      queryKey === pendingKey ? '/api/library/pending' : '/api/library/scrape-failed'
    )
  }))
  const unsubscribe = observers.map(observer => observer.subscribe(() => {}))
  onTestFinished(() => unsubscribe.forEach(stop => stop()))
  await save(next)
  for (const observer of observers) {
    expect(observer.getCurrentResult().data).toEqual({ count: 0 })
  }
})

test('a rejected source save keeps the saved switch and statistics', async () => {
  const { client, save, next, fetch } = await sourceSettingsFixture(true)
  await expect(save(next)).rejects.toMatchObject({ message: '存储源保存失败', status: 400 })
  const configured = client.getQueryData<StorageSource[]>(sourcesKey)
  expect(configured?.[0]?.config?.scrape_enabled).toBe('true')
  expect(client.getQueryData(pendingKey)).toEqual({ count: 7 })
  expect(client.getQueryData(failedKey)).toEqual({ count: 2 })
  expect(fetch.mock.calls.filter(([path]) => path === '/api/library/pending')).toHaveLength(1)
  expect(fetch.mock.calls.filter(([path]) => path === '/api/library/scrape-failed')).toHaveLength(1)
})
