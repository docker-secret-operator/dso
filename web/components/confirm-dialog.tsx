'use client'

import { useEffect, useRef } from 'react'
import { Button } from '@/components/ui/button'

/**
 * Modal confirmation for a destructive action. Escape and Cancel dismiss it, focus starts
 * on Cancel (the safe choice), and Tab stays inside the dialog.
 */
export function ConfirmDialog({
  title,
  description,
  confirmLabel,
  busy = false,
  confirmTestId,
  cancelTestId = 'revoke-cancel',
  onConfirm,
  onCancel,
}: {
  title: string
  description: React.ReactNode
  confirmLabel: string
  busy?: boolean
  confirmTestId?: string
  cancelTestId?: string
  onConfirm: () => void
  onCancel: () => void
}) {
  const cancelRef = useRef<HTMLButtonElement>(null)
  const boxRef = useRef<HTMLDivElement>(null)

  useEffect(() => {
    const previous = document.activeElement as HTMLElement | null
    cancelRef.current?.focus()
    function onKey(e: KeyboardEvent) {
      if (e.key === 'Escape') {
        e.stopPropagation()
        onCancel()
      } else if (e.key === 'Tab' && boxRef.current) {
        const f = Array.from(boxRef.current.querySelectorAll<HTMLElement>('button:not([disabled])'))
        if (f.length === 0) return
        const first = f[0]
        const last = f[f.length - 1]
        if (e.shiftKey && document.activeElement === first) {
          e.preventDefault()
          last.focus()
        } else if (!e.shiftKey && document.activeElement === last) {
          e.preventDefault()
          first.focus()
        }
      }
    }
    document.addEventListener('keydown', onKey)
    return () => {
      document.removeEventListener('keydown', onKey)
      previous?.focus?.()
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 px-4 backdrop-blur-sm">
      <div
        ref={boxRef}
        role="alertdialog"
        aria-modal="true"
        aria-labelledby="confirm-title"
        aria-describedby="confirm-desc"
        className="w-full max-w-md rounded-xl border border-border bg-card p-6 text-card-foreground shadow-2xl"
      >
        <h2 id="confirm-title" className="text-base font-semibold text-foreground">
          {title}
        </h2>
        <p id="confirm-desc" className="mt-2 text-sm leading-relaxed text-muted-foreground">
          {description}
        </p>
        <div className="mt-6 flex justify-end gap-2.5">
          <Button ref={cancelRef} variant="outline" size="sm" onClick={onCancel} data-testid={cancelTestId} className="h-8 text-xs">
            Cancel
          </Button>
          <Button variant="destructive" size="sm" disabled={busy} onClick={onConfirm} data-testid={confirmTestId} className="h-8 text-xs">
            {confirmLabel}
          </Button>
        </div>
      </div>
    </div>
  )
}
