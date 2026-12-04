import { useQueryClient } from '@tanstack/react-query'
import { useId, useState, type FormEvent } from 'react'

import { apiPost, describeApiError } from '@/api/client'
import { panKeys } from '@/api/pan'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  DialogTrigger
} from '@/components/ui/dialog'
import { Field, FieldError, FieldLabel } from '@/components/ui/field'
import { Input } from '@/components/ui/input'

export function CookieLoginDialog({
  accountID,
  onAuthorized
}: {
  accountID: string
  onAuthorized: (accountID: string) => void
}) {
  const id = useId()
  const client = useQueryClient()
  const [open, setOpen] = useState(false)
  const [pending, setPending] = useState(false)
  const [error, setError] = useState('')

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (pending) return
    const form = event.currentTarget
    const cookie = new FormData(form).get('cookie')
    setPending(true)
    setError('')
    try {
      const result = await apiPost<{ account_id: string }>('/api/pan/cookie', {
        cookie,
        account_id: accountID
      })
      form.reset()
      setOpen(false)
      void client.invalidateQueries({ queryKey: panKeys.accounts })
      if (!accountID) onAuthorized(result.account_id)
    } catch (cause) {
      setError(describeApiError(cause))
    } finally {
      setPending(false)
    }
  }

  return (
    <Dialog
      open={open}
      onOpenChange={next => {
        if (!pending) {
          setOpen(next)
          setError('')
        }
      }}
    >
      <DialogTrigger render={<Button variant="outline" size="sm" />}>粘贴 Cookie</DialogTrigger>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>验证 115 Cookie</DialogTitle>
          <DialogDescription>
            验证后可用该账号浏览目录、扫描整理、提交离线下载和播放 STRM。
          </DialogDescription>
        </DialogHeader>
        <form className="grid gap-4" onSubmit={submit}>
          <Field>
            <FieldLabel htmlFor={id}>115 Cookie</FieldLabel>
            <Input
              id={id}
              name="cookie"
              type="password"
              autoComplete="off"
              maxLength={16384}
              required
              disabled={pending}
            />
            {error ? <FieldError>{error}</FieldError> : null}
          </Field>
          <DialogFooter>
            <Button type="submit" disabled={pending}>
              {pending ? '正在验证…' : '验证并保存'}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}
