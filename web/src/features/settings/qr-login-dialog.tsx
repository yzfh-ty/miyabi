import { useQueryClient } from '@tanstack/react-query'
import { CheckCircle2Icon, QrCodeIcon, RefreshCwIcon } from 'lucide-react'
import { QRCodeSVG } from 'qrcode.react'
import { useEffect, useEffectEvent, useRef, useState, type ReactElement } from 'react'
import { toast } from 'sonner'

import {
  invalidatePanSource,
  panKeys,
  useBeginLogin,
  useLoginStatus,
  type LoginProvider,
  type LoginSession
} from '@/api/pan'
import { describeApiError } from '@/api/client'
import { Field, FieldLabel } from '@/components/ui/field'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Button } from '@/components/ui/button'
import { Spinner } from '@/components/ui/spinner'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
  DialogTrigger
} from '@/components/ui/dialog'

const cookieApps: Record<string, string> = {
  alipaymini: '支付宝小程序', wechatmini: '微信小程序', web: '网页端', android: 'Android',
  ios: 'iPhone', ipad: 'iPad', tv: '电视端', apple_tv: 'Apple TV', os_windows: 'Windows',
  os_mac: 'macOS', os_linux: 'Linux', harmony: '鸿蒙'
}

const loginConfig = {
  cookie: {
    title: '扫码获取 115 Cookie',
    description: '选择要登录的客户端，再用 115 手机 App 扫码确认。',
    expiredMessage: '二维码已过期，请重新获取。',
    canceledMessage: '已取消登录，可以重新扫码。',
    refreshExpired: false,
    deferAuthorized: false
  },
  pan: {
    title: '登录 115 网盘',
    description: '请使用 115 手机客户端扫码，并在手机上确认登录。',
    expiredMessage: '二维码已过期，正在刷新。',
    canceledMessage: '已取消授权，可以重新扫码。',
    refreshExpired: true,
    deferAuthorized: false
  },
  guangya: {
    title: '登录光鸭云盘',
    description: '请使用光鸭 App 扫码，并在手机上确认登录。',
    expiredMessage: '二维码已过期，请重新获取。',
    canceledMessage: '已取消授权或会话已被替换，请重新扫码。',
    refreshExpired: false,
    deferAuthorized: true
  }
} as const

export function QrLoginDialog({
  provider,
  children,
  accountID,
  onAuthorized
}: {
  provider: LoginProvider
  children: ReactElement
  accountID?: string
  onAuthorized?: (accountID: string) => void
}) {
  const config = loginConfig[provider]
  const queryClient = useQueryClient()
  const [open, setOpen] = useState(false)
  const [cookieApp, setCookieApp] = useState('alipaymini')
  const login = useBeginLogin(provider, accountID)
  // Binding the Guangya account switches the source card away from its login
  // branch, which unmounts this dialog. Report the account only after the exit
  // animation completes.
  const authorizedAccountID = useRef('')

  function changeOpen(next: boolean) {
    setOpen(next)
    if (next) {
      // Reset before starting a new session so the previous QR is not shown,
      // but keep it mounted while closing so the exit animation stays stable.
      login.reset()
      if (provider !== 'cookie') login.mutate()
    } else {
      void queryClient.invalidateQueries({ queryKey: panKeys.accounts })
    }
  }

  function completeLogin(accountID: string) {
    invalidatePanSource(queryClient)
    if (config.deferAuthorized) authorizedAccountID.current = accountID
    changeOpen(false)
    if (!config.deferAuthorized && onAuthorized && accountID) {
      onAuthorized(accountID)
    }
  }

  function finishClose(next: boolean) {
    if (next) return
    const accountID = authorizedAccountID.current
    authorizedAccountID.current = ''
    if (onAuthorized && accountID) {
      onAuthorized(accountID)
    }
  }

  return (
    <Dialog
      open={open}
      onOpenChange={changeOpen}
      onOpenChangeComplete={config.deferAuthorized ? finishClose : undefined}
    >
      <DialogTrigger render={children} />
      <DialogContent>
        <DialogHeader>
          <DialogTitle>{config.title}</DialogTitle>
          <DialogDescription>{config.description}</DialogDescription>
        </DialogHeader>
        {provider === 'cookie' && (
          <Field>
            <FieldLabel>登录客户端</FieldLabel>
            <Select value={cookieApp} disabled={login.isPending} onValueChange={next => {
              if (!next || next === cookieApp) return
              setCookieApp(next)
              if (login.data || login.isError) login.mutate(next)
            }}>
              <SelectTrigger aria-label="登录客户端"><SelectValue>{cookieApps[cookieApp]}</SelectValue></SelectTrigger>
              <SelectContent>{Object.entries(cookieApps).map(([app, label]) => (
                <SelectItem key={app} value={app}>{label}</SelectItem>
              ))}</SelectContent>
            </Select>
          </Field>
        )}
        {provider === 'cookie' && !login.data && !login.isPending && !login.isError ? (
          <Button onClick={() => login.mutate(cookieApp)}>生成二维码</Button>
        ) : (
          <LoginContent
            provider={provider}
            session={open ? login.data : undefined}
            pending={login.isPending}
            failed={login.isError}
            onRetry={() => login.mutate(provider === 'cookie' ? cookieApp : undefined)}
            onAuthorized={completeLogin}
          />
        )}
      </DialogContent>
    </Dialog>
  )
}

function LoginContent({
  provider,
  session,
  pending,
  failed,
  onRetry,
  onAuthorized
}: {
  provider: LoginProvider
  session?: LoginSession
  pending: boolean
  failed: boolean
  onRetry: () => void
  onAuthorized: (accountID: string) => void
}) {
  const config = loginConfig[provider]
  const status = useLoginStatus(provider, session?.id ?? '')
  const state = status.data?.state
  // A failing poll retries on its own budget before it reports an error, so an
  // error is a run of failures long enough to mean the backend is unreachable.
  // Until then the last answer stays on screen and the retries only show as such.
  const exhausted = status.isError
  const retrying = !exhausted && status.failureCount > 0
  const deadCode = failed || state === 'expired' || state === 'canceled'
  // A failing poll keeps the QR code on screen: it is the one the user is aiming
  // at, and it may still be live once the connection recovers.
  const showQR = session !== undefined && !deadCode
  const needsRetry = exhausted || deadCode
  const refreshedSessionId = useRef<string | null>(null)
  // onAuthorized changes identity on every parent render; an effect event reads
  // the latest one without re-running the effect. The status query stops polling
  // once authorized, so this runs once per login session.
  const onAuthorizedEvent = useEffectEvent(onAuthorized)

  useEffect(() => {
    if (state !== 'authorized' || !session?.id) return
    onAuthorizedEvent(status.data?.account_id ?? '')
  }, [state, status.data?.account_id, session?.id])

  // An expired code is the provider saying this QR is dead, so replacing it
  // costs the user nothing. Only the 115 flow refreshes automatically; a
  // cancellation is always the user's own doing.
  useEffect(() => {
    if (!config.refreshExpired || state !== 'expired' || !session?.id) return
    if (refreshedSessionId.current === session.id) return
    refreshedSessionId.current = session.id
    toast.info('二维码已过期，已刷新')
    onRetry()
  }, [config.refreshExpired, state, session?.id, onRetry])

  let message = '等待扫码'
  if (pending) {
    message = '正在获取二维码…'
  } else if (failed) {
    message = '二维码获取失败，请检查后端服务和网络后重试。'
  } else if (exhausted) {
    message = provider === 'cookie' ? describeApiError(status.error) : '登录未完成，请重新获取二维码。'
  } else if (state === 'expired') {
    message = config.expiredMessage
  } else if (state === 'canceled') {
    message = config.canceledMessage
  } else if (state === 'scanned') {
    message = '已扫码，请在手机上确认登录'
  } else if (state === 'authorized') {
    message = '登录成功'
  } else if (retrying) {
    message = '网络异常，正在重试…'
  }

  return (
    <div className="flex flex-col items-center gap-5">
      <div className="flex aspect-square w-full max-w-64 items-center justify-center overflow-hidden rounded-2xl border bg-muted">
        {pending ? (
          <Spinner className="size-8 text-muted-foreground" />
        ) : showQR ? (
          session.provider === 'pan' ? (
            <img
              src={session.qr_code}
              width={256}
              height={256}
              alt="登录二维码"
              className="size-full bg-white object-contain p-3"
            />
          ) : (
            <div className="size-full bg-white p-3">
              <QRCodeSVG
                value={session.qr_code_url}
                size={256}
                level="M"
                bgColor="#ffffff"
                fgColor="#000000"
                title={config.title}
                className="size-full"
              />
            </div>
          )
        ) : (
          <QrCodeIcon className="size-12 text-muted-foreground" />
        )}
      </div>
      <p className="flex items-center gap-2 text-center text-sm text-muted-foreground">
        {state === 'scanned' ? <CheckCircle2Icon className="size-4 shrink-0 text-success" /> : null}
        {message}
      </p>
      {needsRetry && !pending ? (
        <Button type="button" variant="outline" onClick={onRetry}>
          <RefreshCwIcon data-icon="inline-start" />
          重新获取二维码
        </Button>
      ) : null}
    </div>
  )
}
