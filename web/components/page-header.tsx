import * as React from 'react'
import { formatDistanceToNow } from 'date-fns'
import { RefreshCcw } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { cn } from '@/lib/utils'

/** Standard page frame: the same width, gutters and rhythm on every console page. */
export function PageContainer({ className, ...props }: React.HTMLAttributes<HTMLDivElement>) {
  return <div className={cn('mx-auto w-full max-w-[1440px] space-y-6 px-6 py-6 lg:px-8', className)} {...props} />
}

/** Standard page header: title (h1), optional badge, description and right-aligned actions. */
export function PageHeader({
  title,
  description,
  badge,
  actions,
}: {
  title: React.ReactNode
  description?: React.ReactNode
  badge?: React.ReactNode
  actions?: React.ReactNode
}) {
  return (
    <header className="border-b border-border/70 pb-5">
      <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
        <div>
          <div className="flex items-center gap-2.5">
            <h1 className="text-2xl font-bold tracking-tight text-foreground">{title}</h1>
            {badge}
          </div>
          {description && <p className="mt-1 text-xs text-muted-foreground sm:text-sm">{description}</p>}
        </div>
        {actions && <div className="flex flex-wrap items-center gap-3">{actions}</div>}
      </div>
    </header>
  )
}

/** "Updated … ago" label plus a Refresh button, identical on every page that has one. */
export function RefreshControl({
  lastUpdated,
  loading,
  onRefresh,
}: {
  lastUpdated: Date | null
  loading: boolean
  onRefresh: () => void
}) {
  return (
    <>
      <div className="text-xs font-mono text-muted-foreground/70">
        {lastUpdated ? `Updated ${formatDistanceToNow(lastUpdated, { addSuffix: true })}` : 'Loading…'}
      </div>
      <Button
        variant="outline"
        size="sm"
        onClick={onRefresh}
        disabled={loading}
        className="h-8 gap-1.5 text-xs font-medium text-muted-foreground hover:text-foreground"
      >
        <RefreshCcw className={cn('h-3.5 w-3.5', loading && 'animate-spin')} />
        <span>Refresh</span>
      </Button>
    </>
  )
}
