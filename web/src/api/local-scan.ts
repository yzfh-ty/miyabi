import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { apiGet, apiPut } from '@/api/client'

export type LocalScanConfig = {
  watch_enabled: boolean
  enabled: boolean
  interval_minutes: number
}
const key = ['settings', 'local-scan'] as const
export function useLocalScanConfig() {
  return useQuery({ queryKey: key, queryFn: ({ signal }) => apiGet<LocalScanConfig>('/api/settings/local-scan', undefined, signal) })
}
export function useUpdateLocalScanConfig() {
  const client = useQueryClient()
  return useMutation({
    mutationFn: (config: LocalScanConfig) => apiPut<LocalScanConfig>('/api/settings/local-scan', config),
    onSuccess: config => { client.setQueryData(key, config) }
  })
}
