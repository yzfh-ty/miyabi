import { createFileRoute } from '@tanstack/react-router'

import { EventsSection } from '@/features/settings/events-section'
import { SettingsCard } from '@/features/settings/shared'

export const Route = createFileRoute('/settings/events')({
  component: SettingsEventsPage
})

function SettingsEventsPage() {
  return (
    <SettingsCard>
      <EventsSection />
    </SettingsCard>
  )
}
