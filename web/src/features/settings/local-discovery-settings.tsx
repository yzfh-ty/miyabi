import { useState } from 'react'
import { toast } from 'sonner'
import { describeApiError } from '@/api/client'
import { type LocalScanConfig, useLocalScanConfig, useUpdateLocalScanConfig } from '@/api/local-scan'
import { InlineError } from '@/components/error-state'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Switch } from '@/components/ui/switch'
import { SettingRow, SettingsActions, SettingsLoading } from './shared'

export function LocalDiscoverySettings() {
  const query = useLocalScanConfig()
  return <>
    {query.isPending ? <SettingsLoading /> : null}
    {query.isError ? <InlineError onRetry={() => void query.refetch()}>无法读取本地目录监控设置</InlineError> : null}
    {query.data ? <DiscoveryForm key={JSON.stringify(query.data)} config={query.data} /> : null}
  </>
}
function DiscoveryForm({ config }: { config: LocalScanConfig }) {
  const [watch, setWatch] = useState(config.watch_enabled)
  const [enabled, setEnabled] = useState(config.enabled)
  const [interval, setInterval] = useState(String(config.interval_minutes))
  const update = useUpdateLocalScanConfig()
  const value = Number(interval)
  const valid = Number.isInteger(value) && value >= 1 && value <= 10080
  const dirty = watch !== config.watch_enabled || enabled !== config.enabled || value !== config.interval_minutes
  const save = () => update.mutate({ watch_enabled: watch, enabled, interval_minutes: value }, {
    onSuccess: () => toast.success('已保存本地目录监控设置'),
    onError: error => toast.error(describeApiError(error))
  })
  return <div className="space-y-3">
    <SettingRow title="实时监控本地目录" description="发现新增或移入的 STRM，等待写入完成后自动入库；只监控已启用的本地源。">
      <Switch aria-label="实时监控本地目录" checked={watch} onCheckedChange={setWatch} disabled={update.isPending} />
    </SettingRow>
    <SettingRow title="定时补漏扫描" description="补查监控遗漏和停机期间新增的文件，不会重复搜索已有影片的字幕。">
      <Switch aria-label="定时补漏扫描" checked={enabled} onCheckedChange={setEnabled} disabled={update.isPending} />
    </SettingRow>
    {enabled ? <SettingRow title="补漏扫描间隔（分钟）" description="1～10080 分钟；保存后重新计时。">
      <Input aria-label="补漏扫描间隔（分钟）" className="w-28" type="number" min={1} max={10080} value={interval} onChange={event => setInterval(event.target.value)} disabled={update.isPending} />
    </SettingRow> : null}
    <p className="text-xs text-muted-foreground">字幕仅在首次入库、重建或手动操作时检查。</p>
    <SettingsActions><Button onClick={save} disabled={update.isPending || !dirty || !valid}>{update.isPending ? '正在保存…' : '保存监控设置'}</Button></SettingsActions>
  </div>
}
