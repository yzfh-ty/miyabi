import { useState } from 'react'
import { Trash2Icon } from 'lucide-react'
import { toast } from 'sonner'

import { isTaskActive, type ScanTask, useRemoveScans } from '@/api/tasks'
import { ConfirmDialog } from '@/components/confirm-dialog'
import { Button } from '@/components/ui/button'
import { scanTitle } from './task-progress-model'

type Props = { task: ScanTask } | { queued: number[] }

export function RemoveScanButton(props: Props) {
  const [selection, setSelection] = useState<number[]>()
  const remove = useRemoveScans()
  const task = 'task' in props ? props.task : undefined
  if (task?.offline_task_id) return null
  const label =
    task?.status === 'running'
      ? '停止并删除'
      : task && !isTaskActive(task)
        ? '删除记录'
        : '删除任务'
  const title = task ? scanTitle(task) + ' #' + task.id : ''
  const count = selection?.length ?? 0
  const confirm = () => {
    if (!selection?.length || remove.isPending) return
    remove.mutate(task ? { id: task.id } : { ids: selection }, {
      onSuccess: ({ removed }) => {
        setSelection(undefined)
        if (!task) toast.success('已移除 ' + removed.length + ' 个等待任务')
      }
    })
  }
  return (
    <>
      {'queued' in props ? (
        <Button size="sm" variant="outline" onClick={() => setSelection(props.queued)}>
          <Trash2Icon data-icon="inline-start" />
          清空等待 ({props.queued.length})
        </Button>
      ) : (
        <Button
          type="button"
          size="icon"
          variant="ghost"
          className="text-muted-foreground hover:text-destructive"
          aria-label={label + ' ' + title}
          title={label}
          onClick={() => setSelection([props.task.id])}
        >
          <Trash2Icon />
        </Button>
      )}
      <ConfirmDialog
        open={!!selection}
        onOpenChange={open => {
          if (!open) setSelection(undefined)
        }}
        title={task ? label + '？' : `清空 ${count} 个等待任务？`}
        description={
          task ? (
            <span className="wrap-anywhere">
              {title}。
              {isTaskActive(task)
                ? '停止这项任务及其专属刮削工作，保留已完成的处理结果。'
                : '仅移除这条任务记录。'}
              网盘文件和本地媒体都会保留。
            </span>
          ) : (
            '仅移除所选范围内仍在等待的扫描任务。正在运行的任务会继续，网盘文件和本地媒体都会保留。'
          )
        }
        confirmLabel={task ? label : '清空等待'}
        pending={remove.isPending}
        onConfirm={confirm}
      />
    </>
  )
}
