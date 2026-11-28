import { createFileRoute } from '@tanstack/react-router'

import { CloudOrganizeSection } from '@/features/settings/cloud-organize-section'
import { Separator } from '@/components/ui/separator'
import { DownloadSection } from '@/features/settings/download-section'
import { SettingsCard } from '@/features/settings/shared'

export const Route = createFileRoute('/settings/download')({
  component: SettingsDownloadPage
})

function SettingsDownloadPage() {
  return (
    <SettingsCard>
      <DownloadSection />
      <Separator />
      <CloudOrganizeSection />
    </SettingsCard>
  )
}
