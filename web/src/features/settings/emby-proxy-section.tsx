import { useMemo, useState } from 'react'
import { RouteIcon, SaveIcon } from 'lucide-react'
import { toast } from 'sonner'

import { describeApiError } from '@/api/client'
import {
  type EmbyProxySettings,
  type EmbyProxyStatus,
  useEmbyProxyStatus,
  useUpdateEmbyProxy
} from '@/api/emby-proxy'
import { InlineError } from '@/components/error-state'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Spinner } from '@/components/ui/spinner'
import { Switch } from '@/components/ui/switch'
import { SettingRow, SettingsActions, SettingsLoading, SettingsSection } from './shared'

interface EmbyProxyFormData {
  enabled: boolean
  published_port: string
  listen: string
  server_url: string
  api_key: string
  force_direct: boolean
  disable_cors: boolean
}

function statusToFormData(status: EmbyProxyStatus): EmbyProxyFormData {
  return {
    published_port: status.published_port ? String(status.published_port) : '',
    enabled: status.enabled,
    listen: status.listen || ':8091',
    server_url: status.server_url ?? '',
    api_key: status.api_key ?? '',
    force_direct: status.force_direct ?? true,
    disable_cors: status.disable_cors ?? true
  }
}

export function EmbyProxySection() {
  const proxy = useEmbyProxyStatus()
  const [resetToken, setResetToken] = useState(0)

  return (
    <SettingsSection
      icon={<RouteIcon />}
      title="Emby 302 反代"
      description="拦截 Emby 的 .strm 播放请求，在进程内直接换取 115 直链并返回 302 重定向，使播放器直连网盘 CDN，不消耗 Emby 与 Miyabi 服务器流量。"
    >
      {proxy.isError ? (
        <InlineError onRetry={() => void proxy.refetch()} retrying={proxy.isFetching}>
          后端服务暂不可用，无法读取 Emby 302 反代配置。
        </InlineError>
      ) : null}
      {proxy.isPending ? <SettingsLoading /> : null}
      {proxy.data ? (
        <EmbyProxyForm
          key={resetToken}
          status={proxy.data}
          onSaved={() => setResetToken(token => token + 1)}
        />
      ) : null}
    </SettingsSection>
  )
}

function EmbyProxyForm({ status, onSaved }: { status: EmbyProxyStatus; onSaved: () => void }) {
  const updateProxy = useUpdateEmbyProxy()
  const initial = useMemo(() => statusToFormData(status), [status])
  const [form, setForm] = useState<EmbyProxyFormData>(initial)

  const isDirty =
    form.published_port !== initial.published_port ||
    form.enabled !== initial.enabled ||
    form.listen.trim() !== initial.listen.trim() ||
    form.server_url.trim() !== initial.server_url.trim() ||
    form.api_key.trim() !== initial.api_key.trim() ||
    form.force_direct !== initial.force_direct ||
    form.disable_cors !== initial.disable_cors

  const port =
    status.published_port ||
    Number(status.listen_address?.split(':').at(-1) || status.listen.split(':').at(-1))
  const clientAddress = port ? `http://${window.location.hostname}:${port}` : ''
  const validPort =
    !form.published_port ||
    (/^\d+$/.test(form.published_port) &&
      Number(form.published_port) > 0 &&
      Number(form.published_port) <= 65535)
  const needsRetry = form.enabled && status.enabled && !status.running
  const disabled = updateProxy.isPending

  function updateField<K extends keyof EmbyProxyFormData>(key: K, value: EmbyProxyFormData[K]) {
    setForm(prev => ({ ...prev, [key]: value }))
  }

  function handleToggle(checked: boolean) {
    if (checked) {
      updateField('enabled', true)
      return
    }

    updateField('enabled', false)
    if (!status.enabled) return

    updateProxy.mutate(
      {
        ...initial,
        enabled: false,
        published_port: Number(initial.published_port)
      },
      {
        onSuccess: () => {
          toast.success('已停止 Emby 302 反代')
          onSaved()
        },
        onError: error => {
          toast.error(describeApiError(error))
          setForm(initial)
        }
      }
    )
  }

  function handleSave() {
    const listen = form.listen.trim() || ':8091'
    const payload: EmbyProxySettings = {
      enabled: form.enabled,
      published_port: Number(form.published_port),
      listen,
      server_url: form.server_url.trim(),
      api_key: form.api_key.trim(),
      force_direct: form.force_direct,
      disable_cors: form.disable_cors
    }

    updateProxy.mutate(payload, {
      onSuccess: updated => {
        if (updated.running) {
          toast.success('Emby 302 反代已生效', {
            description: `监听地址：${updated.listen_address || updated.listen}`
          })
        } else {
          toast.success('Emby 302 反代设置已保存')
        }
        onSaved()
      },
      onError: error => {
        toast.error(describeApiError(error))
      }
    })
  }

  return (
    <>
      <SettingRow
        title="运行状态"
        description={
          status.last_error
            ? `启动异常：${status.last_error}`
            : status.running
              ? `监听 ${status.listen_address || status.listen}，转发至 ${status.effective_server_url || '未配置 Emby 地址'}`
              : '未运行；启用后客户端可直接连接反代端口访问 Emby'
        }
        inline
      >
        <Badge
          variant={status.running ? 'default' : status.last_error ? 'destructive' : 'secondary'}
        >
          {status.running ? '运行中' : status.last_error ? '异常' : '已停止'}
        </Badge>
      </SettingRow>

      <SettingRow
        title="启用 Emby 302 反代"
        description="开启独立监听端口代理 Emby，保存后立即热生效，无需重启容器"
        inline
      >
        <Switch
          checked={form.enabled}
          disabled={disabled}
          aria-label="启用 Emby 302 反代"
          onCheckedChange={handleToggle}
        />
      </SettingRow>

      {form.enabled ? (
        <>
          <SettingRow
            title="反代监听地址"
            description="例如 :8091。Docker 部署时请同步映射该端口（-p 8091:8091）"
          >
            <Input
              autoFocus={form.enabled && !initial.enabled}
              value={form.listen}
              placeholder=":8091"
              disabled={disabled}
              onChange={e => updateField('listen', e.target.value)}
            />
          </SettingRow>

          <SettingRow
            title="宿主机发布端口（可选）"
            description="填写 Docker 端口映射左侧的端口。留空使用监听端口。"
          >
            <Input
              type="number"
              min="1"
              max="65535"
              aria-label="宿主机发布端口"
              value={form.published_port}
              onChange={e => updateField('published_port', e.target.value)}
            />
          </SettingRow>
          {status.running && clientAddress ? (
            <SettingRow title="客户端访问地址" description="局域网播放器连接此地址访问 Emby">
              <code>{clientAddress}</code>
            </SettingRow>
          ) : null}
          <SettingRow
            title="上游 Emby 地址（可选）"
            description="留空自动复用上方「Emby」设置中的服务器地址；未开启 Emby 通知时也可单独填写"
          >
            <Input
              value={form.server_url}
              placeholder={status.effective_server_url || 'http://192.168.1.100:8096'}
              disabled={disabled}
              onChange={e => updateField('server_url', e.target.value)}
            />
          </SettingRow>

          <SettingRow
            title="上游 Emby API Key（可选）"
            description="留空自动复用上方「Emby」设置中的 API Key，用于查询 .strm 媒体路径"
          >
            <Input
              type="password"
              value={form.api_key}
              placeholder="留空复用 Emby API Key"
              disabled={disabled}
              onChange={e => updateField('api_key', e.target.value)}
            />
          </SettingRow>

          <SettingRow
            title="STRM 强制直连（禁止转码）"
            description="改写 .strm 影片的 PlaybackInfo 响应，关闭转码并强制客户端走 DirectPlay 302"
            inline
          >
            <Switch
              checked={form.force_direct}
              disabled={disabled}
              aria-label="STRM 强制直连"
              onCheckedChange={checked => updateField('force_direct', checked)}
            />
          </SettingRow>

          <SettingRow
            title="修复 Emby Web 跨域播放"
            description="自动修补 basehtmlplayer.js 移除 crossorigin=anonymous，解决浏览器直连 115 CDN 的 CORS 报错"
            inline
          >
            <Switch
              checked={form.disable_cors}
              disabled={disabled}
              aria-label="修复 Emby Web 跨域播放"
              onCheckedChange={checked => updateField('disable_cors', checked)}
            />
          </SettingRow>

          <SettingsActions>
            <Button
              type="button"
              disabled={disabled || !validPort || (!isDirty && !needsRetry)}
              onClick={handleSave}
            >
              {updateProxy.isPending ? (
                <Spinner data-icon="inline-start" />
              ) : (
                <SaveIcon data-icon="inline-start" />
              )}
              {needsRetry && !isDirty ? '重试启动' : '保存并生效'}
            </Button>
          </SettingsActions>
        </>
      ) : null}
    </>
  )
}
