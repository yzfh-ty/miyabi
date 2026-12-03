import { createFileRoute } from '@tanstack/react-router'

import { Separator } from '@/components/ui/separator'
import { JavDBAccountSection } from '@/features/settings/javdb-account-section'
import { MagnetSourcesSection } from '@/features/settings/magnet-sources-section'
import { ActorSourcesSection, ScrapingSection } from '@/features/settings/scraping-section'
import { SettingsCard } from '@/features/settings/shared'

export const Route = createFileRoute('/settings/metadata')({
  component: SettingsMetadataPage
})

function SettingsMetadataPage() {
  return (
    <SettingsCard>
      <JavDBAccountSection />
      <Separator />
      <ScrapingSection />
      <Separator />
      <ActorSourcesSection />
      <Separator />
      <MagnetSourcesSection />
    </SettingsCard>
  )
}
