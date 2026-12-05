import {
  keepPreviousData,
  queryOptions,
  useMutation,
  useQuery,
  useQueryClient,
  type QueryClient
} from '@tanstack/react-query'

import { apiDelete, apiGet, apiPost, apiPut } from '@/api/client'
import { libraryKeys, offlineKeys, panKeys } from '@/api/keys'
import { resetMovieStates } from '@/api/movie-states'

export type PanDirectory = {
  id: string
  name: string
  path: string
}

type PanSpaceAmount = {
  bytes: number
  formatted: string
}

export type PanAccount = {
  id: string
  name: string
  avatar: string
  level: string
  space: {
    total: PanSpaceAmount
    used: PanSpaceAmount
    remaining: PanSpaceAmount
  }
}

export type PanAccountStatus = {
  account_id?: string
  provider?: string
  connected: boolean
  rate_limited?: boolean
  account?: PanAccount
  directory?: PanDirectory
  download_directory?: PanDirectory
  prescraped_directories?: PanDirectory[]
}

type PanFilePage = {
  files: { id: string; name: string; is_directory: boolean }[]
  path: { id: string; name: string }[]
  total: number
  has_more: boolean
}

export type LoginProvider = 'guangya' | 'cookie' | 'pikpak'

export type PanLoginState = 'waiting' | 'scanned' | 'authorized' | 'expired' | 'canceled'

export type LoginSession = {
  id: string
  qr_code_url: string
}


type PanLoginStatus = {
  state: PanLoginState
  account_id?: string
}

const loginProviderConfig = {
  cookie: { path: '/api/pan/cookie/login', queryKey: panKeys.login, pollInterval: 1500 },
  guangya: { path: '/api/pan/guangya/login', queryKey: panKeys.guangyaLogin, pollInterval: 2000 },
  pikpak: { path: '/api/pan/pikpak/login', queryKey: panKeys.pikpakLogin, pollInterval: 2000 }
} as const

export { panKeys }

export function invalidatePanSource(queryClient: QueryClient) {
  void queryClient.invalidateQueries({ queryKey: libraryKeys.all })
  void queryClient.invalidateQueries({ queryKey: offlineKeys.all })
  void resetMovieStates(queryClient)
}

export function useBeginLogin(provider: LoginProvider, accountID?: string) {
  return useMutation({
    mutationFn: async (cookieApp?: string): Promise<LoginSession> => {
      if (provider === 'cookie') {
        return apiPost<LoginSession>(loginProviderConfig.cookie.path, {
          app: cookieApp,
          account_id: accountID
        })
      }
      if (provider === 'guangya') {
        return apiPost<LoginSession>(loginProviderConfig.guangya.path)
      }
      return apiPost<LoginSession>(loginProviderConfig.pikpak.path)
    },
    gcTime: 0
  })
}

export function loginStatusOptions(provider: LoginProvider, id: string) {
  const config = loginProviderConfig[provider]
  return queryOptions({
    queryKey: config.queryKey(id),
    queryFn: ({ signal }) =>
      apiGet<PanLoginStatus>(`${config.path}/${encodeURIComponent(id)}`, undefined, signal),
    enabled: id !== '',
    // Four retries plus the first attempt preserve the five-failure budget.
    retry: 4,
    retryDelay: config.pollInterval,
    staleTime: 0,
    gcTime: 0,
    refetchOnReconnect: false,
    refetchInterval: query => {
      if (query.state.status === 'error') return false
      const state = query.state.data?.state
      return !state || state === 'waiting' || state === 'scanned' ? config.pollInterval : false
    }
  })
}

export function useLoginStatus(provider: LoginProvider, id: string) {
  return useQuery(loginStatusOptions(provider, id))
}

export function usePanAccounts() {
  return useQuery({
    queryKey: panKeys.accounts,
    queryFn: ({ signal }) => apiGet<PanAccountStatus[]>('/api/pan/accounts', undefined, signal)
  })
}

export function usePanAccountStatus(accountID: string) {
  return useQuery({
    queryKey: panKeys.accountStatus(accountID),
    queryFn: ({ signal }) =>
      apiGet<PanAccountStatus>(
        `/api/pan/accounts/${encodeURIComponent(accountID)}`,
        undefined,
        signal
      ),
    enabled: accountID !== '',
    // The profile comes from a remote provider call and rarely changes.
    staleTime: query => (query.state.data?.rate_limited ? 0 : 6 * 60 * 60 * 1000)
  })
}

export function usePanAccountFiles(accountID: string, directoryID: string, page: number) {
  return useQuery({
    queryKey: panKeys.accountFiles(accountID, directoryID, page),
    placeholderData: keepPreviousData,
    queryFn: ({ signal }) =>
      apiGet<PanFilePage>(
        `/api/pan/accounts/${encodeURIComponent(accountID)}/files`,
        {
          directory_id: directoryID,
          page
        },
        signal
      )
  })
}

export function useSelectPanAccountDirectory(accountID: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (input: string | { id: string; download_id: string; prescraped_ids?: string[] }) =>
      apiPut<PanDirectory>(
        `/api/pan/accounts/${encodeURIComponent(accountID)}/directory`,
        typeof input === 'string' ? { id: input } : input
      ),
    onSuccess: () => {
      invalidatePanSource(queryClient)
      void queryClient.invalidateQueries({ queryKey: panKeys.accounts })
      void queryClient.invalidateQueries({ queryKey: panKeys.accountStatus(accountID) })
    }
  })
}

export function useClearPanAccountDirectory(accountID: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: () =>
      apiDelete<void>(`/api/pan/accounts/${encodeURIComponent(accountID)}/directory`),
    onSuccess: () => {
      invalidatePanSource(queryClient)
      void queryClient.invalidateQueries({ queryKey: panKeys.accounts })
      void queryClient.invalidateQueries({ queryKey: panKeys.accountStatus(accountID) })
    }
  })
}

export function useDisconnectPanAccount(accountID: string) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: () => apiDelete<void>(`/api/pan/accounts/${encodeURIComponent(accountID)}`),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: panKeys.accounts })
      void queryClient.removeQueries({ queryKey: panKeys.accountStatus(accountID) })
      invalidatePanSource(queryClient)
    }
  })
}
