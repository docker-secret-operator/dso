import type { LucideIcon } from 'lucide-react'

import { cn } from '@/lib/utils'

interface EmptyStateProps extends React.HTMLAttributes<HTMLDivElement> {
  icon: LucideIcon
  title: string
  description?: string
  action?: React.ReactNode
  nextStep?: string
  nextStepIcon?: LucideIcon
  compact?: boolean
}

function EmptyState({
  icon: Icon,
  title,
  description,
  action,
  nextStep,
  nextStepIcon: NextStepIcon,
  compact = false,
  className,
  ...props
}: EmptyStateProps) {
  return (
    <div
      className={cn(
        'flex flex-col items-center justify-center text-center',
        compact ? 'py-4 px-2 sm:py-5 sm:px-4' : 'py-6 px-4 sm:py-8 sm:px-6',
        className
      )}
      {...props}
    >
      <div className="flex h-9 w-9 items-center justify-center rounded-xl border border-border/80 bg-secondary/50 text-muted-foreground shadow-xs">
        <Icon className="h-4 w-4" strokeWidth={1.75} />
      </div>
      <div className="mt-2.5 max-w-md space-y-1">
        <p className="text-sm font-semibold text-foreground">{title}</p>
        {description && <p className="text-xs leading-relaxed text-muted-foreground">{description}</p>}
      </div>
      {nextStep && (
        <div className="mt-3.5 flex w-full min-w-0 flex-col items-start gap-2.5 rounded-lg border border-border/70 bg-secondary/30 p-3 sm:flex-row sm:items-center sm:gap-3 sm:p-3.5">
          <div className="flex items-center gap-2 shrink-0">
            {NextStepIcon && <NextStepIcon className="h-3.5 w-3.5 text-primary shrink-0" />}
            <span className="shrink-0 whitespace-nowrap rounded-md bg-secondary px-2 py-0.5 text-xs font-semibold text-foreground">
              Next step
            </span>
          </div>
          <span className="min-w-0 flex-1 text-left text-xs leading-relaxed text-muted-foreground">
            {nextStep}
          </span>
          {action && <div className="shrink-0 self-start sm:self-center">{action}</div>}
        </div>
      )}
      {!nextStep && action && <div className="mt-3">{action}</div>}
    </div>
  )
}

export { EmptyState }
