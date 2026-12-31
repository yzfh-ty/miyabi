import { useEffect, useEffectEvent, useState } from 'react'
import { RadioTowerIcon } from 'lucide-react'
import { QRCodeSVG } from 'qrcode.react'
import { toast } from 'sonner'

import { describeApiError } from '@/api/client'
import { type EventAccount, useEventAccount, useEventSettings, useSaveInterval } from '@/api/events'
import { InlineError } from '@/components/error-state'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle
} from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Spinner } from '@/components/ui/spinner'
import { Switch } from '@/components/ui/switch'
import { SettingRow, SettingsLoading, SettingsSection } from './shared'

export function EventsSection() {
  const settings = useEventSettings()
  const accounts = settings.data?.accounts ?? []
  return (
    <SettingsSection
      icon={<RadioTowerIcon />}
      title="115 事件监控"
      description="新增影片自动生成 STRM。普通目录自动刮削，已刮削目录沿用网盘中的元数据。"
    >
      {settings.isError ? (
        <InlineError onRetry={() => void settings.refetch()} retrying={settings.isFetching}>
          无法读取事件监控设置，请稍后重试。
        </InlineError>
      ) : null}
      {settings.isPending ? <SettingsLoading rows={2} /> : null}
      {settings.data && !accounts.length ? (
        <p className="text-sm text-muted-foreground">请先在「存储源」中挂载 115 目录。</p>
      ) : null}
      {accounts.map(account => (
        <AccountRow key={account.account_id} account={account} multiple={accounts.length > 1} />
      ))}
      {settings.data ? <IntervalForm minutes={settings.data.minutes} /> : null}
    </SettingsSection>
  )
}

function IntervalForm({ minutes }: { minutes: number }) {
  const save = useSaveInterval()
  const [draft, setDraft] = useState<string>()
  const value = Number(draft ?? minutes)
  const valid = Number.isInteger(value) && value >= 1 && value <= 1440
  return (
    <form
      onSubmit={event => {
        event.preventDefault()
        if (!valid || value === minutes || save.isPending) return
        save.mutate(value, {
          onSuccess: () => {
            setDraft(undefined)
            toast.success('查询间隔已保存')
          }
        })
      }}
    >
      <SettingRow
        title="查询间隔"
        description="默认每 5 分钟查询一次 115 生活事件。"
        error={valid ? null : '请输入 1 至 1440 的整数'}
      >
        <div className="flex items-center gap-2">
          <Input
            type="number"
            min={1}
            max={1440}
            step={1}
            required
            className="w-22"
            aria-label="查询间隔（分钟）"
            aria-invalid={!valid}
            value={draft ?? minutes}
            disabled={save.isPending}
            onChange={event => setDraft(event.target.value)}
          />
          <span className="text-sm text-muted-foreground">分钟</span>
          <Button type="submit" disabled={!valid || value === minutes || save.isPending}>
            {save.isPending ? <Spinner /> : null}保存
          </Button>
        </div>
      </SettingRow>
    </form>
  )
}

function displayTime(seconds: number) {
  return new Date(seconds * 1000).toLocaleString('zh-CN', {
    month: 'numeric',
    day: 'numeric',
    hour: '2-digit',
    minute: '2-digit'
  })
}

function AccountRow({ account, multiple }: { account: EventAccount; multiple: boolean }) {
  const { login, disable, status, refresh } = useEventAccount(account.account_id)
  const title = multiple ? '115 账号 ' + account.account_id : '启用事件监控'
  const state = status.data?.state
  const finish = useEffectEvent(() => {
    login.reset()
    void refresh()
    toast.success('已开启事件监控')
  })
  useEffect(() => {
    if (state === 'authorized') finish()
  }, [state])

  let message = ''
  if (login.error || status.error) message = describeApiError(login.error ?? status.error)
  else if (state === 'expired') message = '二维码已过期'
  else if (state === 'canceled') message = '已取消授权'

  return (
    <SettingRow
      title={title}
      inline
      description={
        <>
          {account.mounts
            ? '监控全部 ' + account.mounts + ' 个挂载目录及子目录'
            : '暂无已启用的 115 挂载目录。'}
          {account.error ? <span className="block text-destructive">{account.error}</span> : null}
          {account.retry_at ? (
            <span className="block">下次重试 {displayTime(account.retry_at)}</span>
          ) : null}
          {account.last_check ? (
            <span className="block">上次成功查询 {displayTime(account.last_check)}</span>
          ) : null}
        </>
      }
    >
      <Switch
        aria-label={title}
        checked={account.enabled}
        disabled={disable.isPending || (!account.enabled && account.mounts === 0)}
        onCheckedChange={checked => (checked ? login.mutate() : disable.mutate())}
      />
      <Dialog
        open={!login.isIdle}
        onOpenChange={open => {
          if (!open) login.reset()
        }}
      >
        <DialogContent>
          <DialogHeader>
            <DialogTitle>扫码开启事件监控</DialogTitle>
            <DialogDescription>
              使用 115 App 的挂载账号 {account.account_id}{' '}
              扫码。确认后将开启网盘的「生活」和「最近记录」。关闭监控时，Miyabi
              会清除本地监控授权。
            </DialogDescription>
          </DialogHeader>
          <div className="flex flex-col items-center gap-4">
            {message ? (
              <>
                <p role="alert" className="text-sm text-destructive">
                  {message}
                </p>
                <Button variant="outline" onClick={() => login.mutate()}>
                  重新获取二维码
                </Button>
              </>
            ) : login.data ? (
              <>
                <QRCodeSVG
                  title="115 事件监控二维码"
                  className="size-full max-w-64 rounded-xl border bg-white p-3"
                  level="M"
                  value={login.data.qr_code_url}
                />
                <p role="status" className="text-sm text-muted-foreground">
                  {state === 'scanned' ? '已扫码，请在手机上确认' : '等待扫码'}
                </p>
              </>
            ) : (
              <Spinner aria-label="正在获取二维码" />
            )}
          </div>
        </DialogContent>
      </Dialog>
    </SettingRow>
  )
}
