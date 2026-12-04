import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'

import { apiGet, apiPut } from '@/api/client'

export type EmbyProxySettings = {
  enabled: boolean
  listen: string
  published_port?: number
  server_url?: string
  api_key?: string
  force_direct?: boolean
  disable_cors?: boolean
}

export type EmbyProxyStatus = EmbyProxySettings & {
  running: boolean
  listen_address?: string
  effective_server_url?: string
  last_error?: string
}

export const embyProxyKeys = {
  status: ['settings', 'emby-proxy'] as const
}

export function useEmbyProxyStatus() {
  return useQuery({
    queryKey: embyProxyKeys.status,
    queryFn: ({ signal }) => apiGet<EmbyProxyStatus>('/api/settings/emby-proxy', undefined, signal),
    staleTime: 15_000
  })
}

export function useUpdateEmbyProxy() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (settings: EmbyProxySettings) =>
      apiPut<EmbyProxyStatus>('/api/settings/emby-proxy', settings),
    onSuccess: next => {
      queryClient.setQueryData(embyProxyKeys.status, next)
    },
    onError: () => {
      void queryClient.invalidateQueries({ queryKey: embyProxyKeys.status })
    }
  })
}
