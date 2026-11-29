import { useState } from 'react'
import { useMutation, useQuery } from '@tanstack/react-query'
import { DownloadIcon } from 'lucide-react'
import { toast } from 'sonner'
import { apiGet, apiPost, apiPut, describeApiError } from '@/api/client'
import { usePanAccounts } from '@/api/pan'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { SettingRow, SettingsSection } from './shared'

type OrganizeTask = {
  organize_target_id?: string
  task_id: number
  code: string
  phase: string
  status: string
  progress: number
  error?: string
}
const phases: Record<string, string> = {
  downloading: '下载中',
  organizing: '待整理',
  failed: '失败',
  cancelled: '已取消',
  organized: '已整理',
  available: '待处理'
}
export function CloudOrganizeSection() {
  const accounts = usePanAccounts()
  const [account, setAccount] = useState('')
  const [code, setCode] = useState('')
  const [magnet, setMagnet] = useState('')
  const [target, setTarget] = useState('')
  const [location, setLocation] = useState('0')
  const [page, setPage] = useState(1)
  const files = useQuery({
    queryKey: ['organize-folders', account, location, page],
    queryFn: () =>
      apiGet<{
        files: { id: string; name: string; is_directory: boolean }[]
        path: { id: string; name: string }[]
        has_more: boolean
      }>(`/api/pan/accounts/${encodeURIComponent(account)}/files`, {
        directory_id: location,
        page
      }),
    enabled: !!account
  })
  const activity = useQuery({
    queryKey: ['organize-activity', account],
    queryFn: () => apiGet<{ tasks: OrganizeTask[] }>('/api/offline/tasks', { account_id: account }),
    enabled: !!account,
    refetchInterval: 5000
  })
  const mode = useQuery({
    queryKey: ['download-only', account],
    queryFn: () =>
      apiGet<{ enabled: boolean }>(
        `/api/pan/accounts/${encodeURIComponent(account)}/download-only`
      ),
    enabled: !!account
  })
  const enableMode = useMutation({
    mutationFn: () =>
      apiPut(`/api/pan/accounts/${encodeURIComponent(account)}/download-only`, { enabled: true }),
    onSuccess: () => {
      void mode.refetch()
      toast.success('已启用仅下载整理模式，此账号不再参与媒体库扫描')
    },
    onError: e => toast.error(describeApiError(e))
  })
  const staging = useMutation({
    mutationFn: () =>
      apiPut(`/api/pan/accounts/${encodeURIComponent(account)}/directory`, { id: location }),
    onSuccess: () => {
      void accounts.refetch()
      toast.success('下载暂存目录已设置')
    },
    onError: e => toast.error(describeApiError(e))
  })
  const add = useMutation({
    mutationFn: () => {
      const hash = magnet.match(/(?:btih:)?([a-fA-F0-9]{40})(?:[^a-fA-F0-9]|$)/)?.[1]
      if (!hash) throw Error('请输入有效的 40 位磁力 Hash 或磁力链接')
      return apiPost('/api/offline/organize', {
        account_id: account,
        code,
        hash,
        target_id: target
      })
    },
    onSuccess: () => {
      toast.success('已加入原离线下载队列，完成后仅在网盘内整理')
      void activity.refetch()
    },
    onError: e => toast.error(describeApiError(e))
  })
  const selected = accounts.data?.find(a => a.account_id === account)
  return (
    <SettingsSection icon={<DownloadIcon />} title="115 下载后整理（独立模式）">
      <p className="text-sm text-muted-foreground">
        复用原离线任务，下载完成后整文件夹移入另一个 115 目录，保留原名；不入库、不刮削、不生成
        STRM。同名冲突会保留原文件并提示。
      </p>
      <SettingRow
        title="115 账号"
        description="请先登录账号，在这里启用仅下载整理模式后，再选择暂存目录和目标目录。"
      >
        <select
          aria-label="整理账号"
          value={account}
          onChange={e => {
            setAccount(e.target.value)
            setLocation('0')
            setPage(1)
            setTarget('')
          }}
          className="rounded border bg-background p-2"
        >
          <option value="">选择账号</option>
          {accounts.data
            ?.filter(a => a.connected && (!a.provider || a.provider === '115'))
            .map(a => (
              <option key={a.account_id} value={a.account_id}>
                {a.account?.name || a.account_id}
              </option>
            ))}
        </select>
      </SettingRow>
      {account ? (
        <Button
          disabled={enableMode.isPending || !!mode.data?.enabled}
          onClick={() => enableMode.mutate()}
        >
          {mode.data?.enabled ? '此账号已隔离媒体库扫描' : '启用仅下载整理模式'}
        </Button>
      ) : null}
      {selected ? (
        <p className="text-sm">
          下载暂存目录：{selected.directory?.path || '尚未挂载，请先在源管理选择'}
        </p>
      ) : null}
      <SettingRow title="影片番号" description="沿用原离线任务的磁力归属校验。">
        <Input value={code} onChange={e => setCode(e.target.value)} placeholder="例如 SNOS-462" />
      </SettingRow>
      <SettingRow title="磁力链接或 Hash" description="使用原项目的离线下载接口提交。">
        <Input value={magnet} onChange={e => setMagnet(e.target.value)} />
      </SettingRow>
      {account ? (
        <div className="space-y-2 rounded border p-3">
          <Button
            size="sm"
            disabled={!mode.data?.enabled || location === '0' || staging.isPending}
            onClick={() => staging.mutate()}
          >
            使用当前目录作为下载暂存目录
          </Button>
          <p className="text-sm">整理目标：{target || '未选择'}</p>
          <div className="flex flex-wrap gap-2">
            <Button
              size="sm"
              variant="outline"
              onClick={() => {
                setLocation('0')
                setPage(1)
              }}
            >
              根目录
            </Button>
            {files.data?.path.map(d => (
              <Button
                key={d.id}
                size="sm"
                variant="outline"
                onClick={() => {
                  setLocation(d.id)
                  setPage(1)
                }}
              >
                {d.name}
              </Button>
            ))}
          </div>
          {files.isError ? <p>目录读取失败，请检查账号登录状态。</p> : null}
          <div className="flex flex-wrap gap-2">
            {files.data?.files
              .filter(f => f.is_directory)
              .map(f => (
                <Button
                  key={f.id}
                  size="sm"
                  variant="outline"
                  onClick={() => {
                    setLocation(f.id)
                    setPage(1)
                  }}
                >
                  {f.name}
                </Button>
              ))}
          </div>
          <div className="flex gap-2">
            <Button size="sm" disabled={page <= 1} onClick={() => setPage(p => p - 1)}>
              上一页
            </Button>
            <Button size="sm" disabled={!files.data?.has_more} onClick={() => setPage(p => p + 1)}>
              下一页
            </Button>
            <Button size="sm" disabled={!files.data} onClick={() => setTarget(location)}>
              使用当前目录作为整理目标
            </Button>
          </div>
        </div>
      ) : null}
      <Button
        disabled={
          !account ||
          !code ||
          !magnet ||
          !target ||
          !selected?.directory ||
          !mode.data?.enabled ||
          add.isPending
        }
        onClick={() => add.mutate()}
      >
        {add.isPending ? '正在提交…' : '添加下载并整理任务'}
      </Button>
      <div className="space-y-2">
        {activity.data?.tasks
          .filter(t => !!t.organize_target_id)
          .map(t => (
            <div key={t.task_id} className="rounded border p-2 text-sm">
              {t.code} · {phases[t.status] || phases[t.phase] || t.status} · {t.progress}%
              {t.error ? <p className="text-destructive">{t.error}</p> : null}
            </div>
          ))}
      </div>
    </SettingsSection>
  )
}
