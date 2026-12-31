import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'

import { apiDelete, apiGet, apiPost, apiPut } from '@/api/client'
import type { LoginSession, PanLoginState } from '@/api/pan'

export type EventAccount = {
  account_id: string
  enabled: boolean
  mounts: number
  last_check?: number
  retry_at?: number
  error?: string
}

type EventSettings = { minutes: number; accounts: EventAccount[] }
const path = '/api/settings/events'
const queryKey = ['settings', 'events'] as const

export function useEventSettings() {
  return useQuery({
    queryKey,
    queryFn: ({ signal }) => apiGet<EventSettings>(path, undefined, signal),
    refetchInterval: 30_000
  })
}

export function useSaveInterval() {
  const client = useQueryClient()
  return useMutation({
    mutationFn: (minutes: number) => apiPut<void>(path, { minutes }),
    meta: { errorTitle: '查询间隔保存失败' },
    onSuccess: () => client.invalidateQueries({ queryKey })
  })
}

export function useEventAccount(accountID: string) {
  const client = useQueryClient()
  const accountPath = path + '/' + encodeURIComponent(accountID)
  const refresh = () => client.invalidateQueries({ queryKey })
  const disable = useMutation({
    mutationFn: () => apiDelete<void>(accountPath),
    meta: { errorTitle: '关闭事件监控失败' },
    onSuccess: refresh
  })
  const login = useMutation({
    mutationFn: () => apiPost<LoginSession>(accountPath + '/login'),
    gcTime: 0
  })
  const sessionID = login.data?.id
  const status = useQuery({
    queryKey: ['event-login', accountID, sessionID],
    queryFn: ({ signal }) =>
      apiPost<{ state: PanLoginState }>(
        accountPath + '/login/' + encodeURIComponent(sessionID ?? ''),
        undefined,
        { signal }
      ),
    enabled: Boolean(sessionID),
    retry: false,
    gcTime: 0,
    refetchOnReconnect: false,
    refetchOnWindowFocus: false,
    refetchInterval: query => {
      const state = query.state.data?.state
      if (query.state.status === 'error') return false
      return state === 'waiting' || state === 'scanned' ? 1500 : false
    }
  })
  return { disable, login, status, refresh }
}
