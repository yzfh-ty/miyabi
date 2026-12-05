import { ChevronLeftIcon, ChevronRightIcon, FolderIcon } from 'lucide-react'
import { useState, type ReactElement } from 'react'

import { usePanAccountFiles, useSelectPanAccountDirectory, type PanDirectory } from '@/api/pan'
import { describeApiError } from '@/api/client'
import { InlineError } from '@/components/error-state'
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
import { DirectoryBreadcrumbs } from './directory-breadcrumbs'
import { DirectoryList } from './directory-list'

export function PanDirectoryDialog({
  accountID,
  provider = '115',
  directory,
  downloadDirectory,
  prescrapedDirectories,
  children
}: {
  accountID: string
  provider?: '115' | 'guangya' | 'pikpak'
  directory?: PanDirectory
  downloadDirectory?: PanDirectory
  prescrapedDirectories?: PanDirectory[]
  children: ReactElement
}) {
  const [open, setOpen] = useState(false)
  const cloud = provider === '115'

  return (
    <Dialog open={open} onOpenChange={setOpen}>
      <DialogTrigger render={children} />
      <DialogContent className="max-h-[calc(100dvh-2rem)] grid-cols-1 overflow-x-hidden overflow-y-auto sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>{cloud ? '选择下载与整理目录' : '选择媒体目录'}</DialogTitle>
          <DialogDescription>
            {cloud
              ? '云下载完成后从临时目录移入整理后目录。已有 NFO、封面或字幕的媒体可添加到已刮削目录。'
              : '进入目标文件夹后，点击“挂载当前目录”。'}
          </DialogDescription>
        </DialogHeader>
        {/* Keep the picker mounted through DialogContent's exit animation. */}
        <DirectoryPicker
          accountID={accountID}
          initialID={(cloud ? downloadDirectory?.id : directory?.id) ?? '0'}
          mountedID={directory?.id}
          cloud={cloud}
          directory={directory}
          downloadDirectory={downloadDirectory}
          prescrapedDirectories={prescrapedDirectories}
          onSelected={() => setOpen(false)}
        />
      </DialogContent>
    </Dialog>
  )
}

function DirectoryPicker({
  accountID,
  initialID,
  mountedID,
  cloud,
  directory,
  downloadDirectory,
  prescrapedDirectories,
  onSelected
}: {
  accountID: string
  initialID: string
  mountedID?: string
  cloud: boolean
  directory?: PanDirectory
  downloadDirectory?: PanDirectory
  prescrapedDirectories?: PanDirectory[]
  onSelected: () => void
}) {
  const [location, setLocation] = useState({ id: initialID, page: 1 })
  const [target, setTarget] = useState<'download' | 'organized' | 'prescraped'>('download')
  const [staging, setStaging] = useState(downloadDirectory)
  const [organized, setOrganized] = useState(directory)
  const [prescraped, setPrescraped] = useState(prescrapedDirectories ?? [])
  const files = usePanAccountFiles(accountID, location.id, location.page)
  const select = useSelectPanAccountDirectory(accountID)
  const mounted = location.id === mountedID
  const unchanged =
    staging?.id === downloadDirectory?.id &&
    organized?.id === directory?.id &&
    prescraped.length === (prescrapedDirectories?.length ?? 0) &&
    prescraped.every(dir => prescrapedDirectories?.some(initial => initial.id === dir.id))

  function navigate(id: string, page = 1) {
    select.reset()
    setLocation({ id, page })
  }

  function chooseCurrent() {
    const path = files.data?.path
    const current = path?.at(-1)
    if (!path || !current) return
    const chosen: PanDirectory = {
      id: location.id,
      name: current.name,
      path:
        '/' +
        path
          .filter(entry => entry.id !== '0')
          .map(entry => entry.name)
          .join('/')
    }
    if (target === 'download') {
      setStaging(chosen)
      setTarget('organized')
      navigate(organized?.id ?? '0')
    } else if (target === 'prescraped') {
      setPrescraped(list => (list.some(dir => dir.id === chosen.id) ? list : [...list, chosen]))
    } else {
      setOrganized(chosen)
      select.reset()
    }
  }

  return (
    <div className="min-w-0 space-y-4">
      {cloud ? (
        <div className="grid min-w-0 grid-cols-2 gap-2">
          {(
            [
              ['download', '临时目录', staging],
              ['organized', '整理后目录', organized],
              ['prescraped', '已刮削目录（可多选）', undefined]
            ] as const
          ).map(([value, label, selected]) => (
            <Button
              key={value}
              type="button"
              variant={target === value ? 'secondary' : 'outline'}
              className="h-auto min-w-0 flex-col items-start gap-1 py-2"
              aria-pressed={target === value}
              disabled={select.isPending}
              onClick={() => {
                setTarget(value)
                navigate(selected?.id ?? '0')
              }}
            >
              <span className="text-sm font-medium">{label}</span>
              <span
                className="w-full truncate text-xs text-muted-foreground"
                title={selected?.path}
              >
                {value === 'prescraped'
                  ? `已选 ${prescraped.length} 个目录`
                  : (selected?.path ?? '未选择')}
              </span>
            </Button>
          ))}
        </div>
      ) : null}
      {cloud && target === 'prescraped' && prescraped.length > 0 ? (
        <ul aria-label="已选的已刮削目录" className="space-y-1">
          {prescraped.map(dir => (
            <li key={dir.id} className="flex items-center gap-2">
              <span className="min-w-0 flex-1 text-sm break-all">{dir.path}</span>
              <Button
                type="button"
                size="sm"
                variant="ghost"
                aria-label={`移除 ${dir.path}`}
                disabled={select.isPending}
                onClick={() => setPrescraped(list => list.filter(item => item.id !== dir.id))}
              >
                移除
              </Button>
            </li>
          ))}
        </ul>
      ) : null}
      <DirectoryBreadcrumbs
        path={files.data?.path}
        currentID={location.id}
        disabled={select.isPending}
        onNavigate={id => navigate(id)}
      />

      <DirectoryList files={files} disabled={select.isPending} onNavigate={id => navigate(id)} />

      <div className="flex items-center justify-between gap-3">
        <span className="text-xs text-muted-foreground">
          第 {location.page} 页{files.data ? ` · 共 ${files.data.total} 项` : ''}
        </span>
        <div className="flex items-center gap-1">
          <Button
            type="button"
            variant="ghost"
            size="icon"
            aria-label="上一页"
            disabled={location.page === 1 || files.isFetching || select.isPending}
            onClick={() => navigate(location.id, location.page - 1)}
          >
            <ChevronLeftIcon />
          </Button>
          <Button
            type="button"
            variant="ghost"
            size="icon"
            aria-label="下一页"
            disabled={
              !files.data?.has_more || files.isError || files.isFetching || select.isPending
            }
            onClick={() => navigate(location.id, location.page + 1)}
          >
            <ChevronRightIcon />
          </Button>
        </div>
      </div>
      {select.isError ? <InlineError>{describeApiError(select.error)}</InlineError> : null}
      <div className="flex flex-wrap justify-end gap-2">
        {cloud ? (
          <>
            <Button
              type="button"
              variant="outline"
              disabled={
                location.id === '0' ||
                (target === 'prescraped' && prescraped.some(dir => dir.id === location.id)) ||
                !files.data ||
                files.isError ||
                files.isFetching ||
                select.isPending
              }
              onClick={chooseCurrent}
            >
              {target === 'prescraped'
                ? prescraped.some(dir => dir.id === location.id)
                  ? '已添加当前目录'
                  : '添加当前目录'
                : target === 'download'
                  ? '选择为临时目录'
                  : '选择为整理后目录'}
            </Button>
            <Button
              type="button"
              disabled={
                !staging ||
                !organized ||
                staging.id === organized.id ||
                unchanged ||
                select.isPending
              }
              onClick={() => {
                if (staging && organized) {
                  select.mutate(
                    {
                      id: organized.id,
                      download_id: staging.id,
                      prescraped_ids: prescraped.map(dir => dir.id)
                    },
                    { onSuccess: onSelected }
                  )
                }
              }}
            >
              {select.isPending ? (
                <Spinner data-icon="inline-start" />
              ) : (
                <FolderIcon data-icon="inline-start" />
              )}
              保存挂载
            </Button>
          </>
        ) : (
          <Button
            type="button"
            disabled={
              mounted || !files.data || files.isError || files.isFetching || select.isPending
            }
            onClick={() => select.mutate(location.id, { onSuccess: onSelected })}
          >
            {select.isPending ? (
              <Spinner data-icon="inline-start" />
            ) : (
              <FolderIcon data-icon="inline-start" />
            )}
            {mounted ? '当前已挂载' : '挂载当前目录'}
          </Button>
        )}
      </div>
    </div>
  )
}
