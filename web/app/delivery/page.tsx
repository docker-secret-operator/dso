'use client'

import { AuthGuard } from '@/components/auth-guard'
import { DeliveryContent } from '@/components/delivery-content'

export default function DeliveryPage() {
  return (
    <AuthGuard>
      <DeliveryContent />
    </AuthGuard>
  )
}
