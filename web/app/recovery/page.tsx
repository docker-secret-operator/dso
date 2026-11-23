'use client'

import { AuthGuard } from '@/components/auth-guard'
import { RecoveryContent } from '@/components/recovery-content'

export default function RecoveryPage() {
  return (
    <AuthGuard>
      <RecoveryContent />
    </AuthGuard>
  )
}
