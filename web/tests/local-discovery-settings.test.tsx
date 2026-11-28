import { renderToStaticMarkup } from 'react-dom/server'
import { expect, test, vi } from 'vitest'
import { LocalDiscoverySettings } from '@/features/settings/local-discovery-settings'

const state = vi.hoisted(() => ({ enabled: true }))
vi.mock('@/api/local-scan', () => ({
 useLocalScanConfig: () => ({ data: { watch_enabled: true, enabled: state.enabled, interval_minutes: 30 }, isPending: false, isError: false }),
 useUpdateLocalScanConfig: () => ({ mutate: vi.fn(), isPending: false })
}))
vi.mock('sonner', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))
test('integrated settings show independent watcher and scheduled fallback', () => {
 state.enabled = true
 const html = renderToStaticMarkup(<LocalDiscoverySettings />)
 expect(html).toContain('实时监控本地目录')
 expect(html).toContain('定时补漏扫描')
 expect(html).toContain('补漏扫描间隔（分钟）')
 expect(html).toContain('字幕仅在首次入库、重建或手动操作时检查')
})
test('disabling scheduled fallback retains realtime monitoring controls', () => {
 state.enabled = false
 const html = renderToStaticMarkup(<LocalDiscoverySettings />)
 expect(html).toContain('实时监控本地目录')
 expect(html).not.toContain('补漏扫描间隔（分钟）')
})
