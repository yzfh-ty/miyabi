import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import { KeyRoundIcon } from 'lucide-react'
import { useState } from 'react'
import { toast } from 'sonner'

import { apiDelete, apiGet, apiPost, describeApiError } from '@/api/client'
import { InlineError } from '@/components/error-state'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { SettingsLoading, SettingsSection } from './shared'

const accountKey = ['settings', 'javdb'] as const

export function JavDBAccountSection() {
  const client = useQueryClient()
  const account = useQuery({
    queryKey: accountKey,
    queryFn: ({ signal }) => apiGet<{ username: string }>('/api/settings/javdb', undefined, signal)
  })
  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const [editing, setEditing] = useState(false)
  const action = useMutation({
    mutationFn: (login: boolean) =>
      login
        ? apiPost<void>('/api/settings/javdb/login', { username: username.trim(), password })
        : apiDelete<void>('/api/settings/javdb'),
    onSuccess: (_, login) => {
      client.setQueryData(accountKey, { username: login ? username.trim() : '' })
      setEditing(false)
      setUsername('')
      setPassword('')
      void client.resetQueries({ queryKey: ['discover', 'tags'] })
      void client.resetQueries({ queryKey: ['discover', 'movies'] })
      toast.success(login ? '已登录 JavDB' : '已退出 JavDB')
    }
  })

  return (
    <SettingsSection
      icon={<KeyRoundIcon />}
      title="JavDB 账号"
      description="登录后可使用发现页的分类浏览。"
    >
      {account.isPending ? (
        <SettingsLoading />
      ) : account.isError ? (
        <InlineError onRetry={() => void account.refetch()} retrying={account.isFetching}>
          无法读取 JavDB 登录状态
        </InlineError>
      ) : account.data.username && !editing ? (
        <div className="flex flex-wrap items-center gap-3">
          <span>当前账号：{account.data.username}</span>
          <Button
            variant="outline"
            disabled={action.isPending}
            onClick={() => {
              setUsername(account.data.username)
              setEditing(true)
              action.reset()
            }}
          >
            重新登录
          </Button>
          <Link to="/discover" search={{ view: 'category' }} className="text-sm underline">
            去分类浏览
          </Link>
          <Button
            variant="outline"
            disabled={action.isPending}
            onClick={() => action.mutate(false)}
          >
            退出登录
          </Button>
        </div>
      ) : (
        <form
          className="max-w-sm space-y-3"
          onSubmit={e => {
            e.preventDefault()
            action.mutate(true)
          }}
        >
          <label className="grid gap-1 text-sm">
            JavDB 用户名
            <Input
              autoComplete="username"
              required
              value={username}
              disabled={action.isPending}
              onChange={e => setUsername(e.target.value)}
            />
          </label>
          <label className="grid gap-1 text-sm">
            JavDB 密码
            <Input
              type="password"
              autoComplete="current-password"
              required
              value={password}
              disabled={action.isPending}
              onChange={e => setPassword(e.target.value)}
            />
          </label>
          <Button type="submit" disabled={action.isPending || !username.trim() || !password}>
            {action.isPending ? '正在登录…' : '登录 JavDB'}
          </Button>
          {editing && (
            <Button
              type="button"
              variant="ghost"
              disabled={action.isPending}
              onClick={() => {
                setEditing(false)
                setPassword('')
                action.reset()
              }}
            >
              取消
            </Button>
          )}
        </form>
      )}
      {action.isError ? (
        <p role="alert" className="text-sm text-destructive">
          {describeApiError(action.error)}
        </p>
      ) : null}
    </SettingsSection>
  )
}
