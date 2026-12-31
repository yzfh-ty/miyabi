import { ListChecksIcon } from 'lucide-react'

import { InlineError } from '@/components/error-state'
import { SettingRow, SettingsLoading, SettingsSection } from '@/features/settings/shared'
import { LibraryPauseButton } from '@/features/tasks/library-pause-button'
import { RemoveScanButton } from '@/features/tasks/remove-scan-button'
import { scanTitle } from '@/features/tasks/task-progress-model'
import { ScanProgressView } from '@/features/tasks/scan-progress'
import { useTaskConnection } from '@/features/tasks/task-events'
import { useActiveScan } from '@/features/tasks/use-active-scan'

export function TasksSection() {
  const { tasks, scans, active } = useActiveScan()
  const connection = useTaskConnection()
  const queued = (scans ?? [])
    .filter(task => task.status === 'queued' && !task.offline_task_id && !task.scan.metadata_total)
    .map(task => task.id)

  return (
    <SettingsSection icon={<ListChecksIcon />} title="任务">
      {tasks.isError ? (
        <InlineError
          onRetry={connection.reconnect}
          retrying={connection.status === 'connecting'}
          retryLabel="重新连接"
        >
          无法读取任务，请启动后端服务后重试。
        </InlineError>
      ) : null}
      <SettingRow title="媒体库进度" description="管理同步与重建进度">
        <div className="flex flex-wrap gap-2">
          {queued.length > 0 && <RemoveScanButton queued={queued} />}
          {active && <LibraryPauseButton paused={!!active.paused} />}
        </div>
      </SettingRow>
      {tasks.isPending && <SettingsLoading rows={1} />}
      {scans?.length === 0 ? (
        <p className="text-xs text-muted-foreground">还没有媒体库任务。</p>
      ) : null}
      <div className="max-h-[32rem] divide-y divide-border overflow-y-auto pr-1">
        {scans?.map(task => (
          <div key={task.id} className="space-y-2 py-3 first:pt-0 last:pb-0">
            <div className="flex items-center gap-2">
              <p
                className="min-w-0 truncate text-sm font-medium"
                title={task.source.directory.path}
              >
                {scanTitle(task)}
              </p>
              <span className="text-xs text-muted-foreground tabular-nums">#{task.id}</span>
              <time
                className="ml-auto shrink-0 text-xs text-muted-foreground tabular-nums"
                dateTime={task.created_at}
              >
                {new Date(task.created_at).toLocaleString('zh-CN', {
                  month: 'numeric',
                  day: 'numeric',
                  hour: '2-digit',
                  minute: '2-digit'
                })}
              </time>
              <RemoveScanButton task={task} />
            </div>
            <ScanProgressView task={task} />
          </div>
        ))}
      </div>
    </SettingsSection>
  )
}
