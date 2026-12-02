import { createFileRoute } from '@tanstack/react-router'

import { Separator } from '@/components/ui/separator'
import { EmbyProxySection } from '@/features/settings/emby-proxy-section'
import { EmbySection } from '@/features/settings/emby-section'
import { MpvSection } from '@/features/settings/mpv-section'
import { SettingsCard } from '@/features/settings/shared'

export const Route = createFileRoute('/settings/outputs')({
  component: SettingsOutputsPage
})

function SettingsOutputsPage() {
  return (
    <SettingsCard>
      <EmbySection />
      <Separator />
      <EmbyProxySection />
      <Separator />
      <MpvSection />
    </SettingsCard>
  )
}
