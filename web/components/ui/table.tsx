import * as React from 'react'

import { cn } from '@/lib/utils'

interface TableProps extends React.HTMLAttributes<HTMLTableElement> {
  /**
   * Accessible name for the horizontally scrollable region that wraps the table.
   * Defaults to the table's own `aria-label`. Give each table a distinct name:
   * the wrapper is a keyboard-focusable landmark region, and a region without a
   * name (or with a generic or duplicated one) is not announced usefully.
   */
  regionLabel?: string
}

const Table = React.forwardRef<HTMLTableElement, TableProps>(
  ({ className, regionLabel, ...props }, ref) => {
    const label = regionLabel ?? props['aria-label']
    return (
      // A scrollable region must be reachable by keyboard (WCAG 2.1.1), else a
      // table wider than its container cannot be scrolled without a mouse. It is
      // exposed as a named region when a label is available.
      <div
        className="w-full overflow-x-auto focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-ring"
        tabIndex={0}
        role={label ? 'region' : undefined}
        aria-label={label}
      >
        <table ref={ref} className={cn('w-full text-xs sm:text-sm', className)} {...props} />
      </div>
    )
  }
)
Table.displayName = 'Table'

const TableHeader = React.forwardRef<HTMLTableSectionElement, React.HTMLAttributes<HTMLTableSectionElement>>(
  ({ className, ...props }, ref) => (
    <thead ref={ref} className={cn('border-b border-border/80 bg-muted/20 backdrop-blur-xs', className)} {...props} />
  )
)
TableHeader.displayName = 'TableHeader'

const TableBody = React.forwardRef<HTMLTableSectionElement, React.HTMLAttributes<HTMLTableSectionElement>>(
  ({ className, ...props }, ref) => <tbody ref={ref} className={cn(className)} {...props} />
)
TableBody.displayName = 'TableBody'

const TableRow = React.forwardRef<HTMLTableRowElement, React.HTMLAttributes<HTMLTableRowElement>>(
  ({ className, ...props }, ref) => (
    <tr
      ref={ref}
      className={cn(
        'border-b border-border/40 text-foreground transition-colors last:border-0 hover:bg-accent/40',
        className
      )}
      {...props}
    />
  )
)
TableRow.displayName = 'TableRow'

const TableHead = React.forwardRef<HTMLTableCellElement, React.ThHTMLAttributes<HTMLTableCellElement>>(
  ({ className, ...props }, ref) => (
    <th
      ref={ref}
      className={cn(
        // Full-strength muted-foreground: the former /80 measured 4.16:1 on the card
        // surface (< WCAG AA 4.5:1 for 11px text); the token itself is 5.89:1.
        'py-2.5 pr-4 text-left text-[11px] font-semibold uppercase tracking-wider text-muted-foreground',
        className
      )}
      {...props}
    />
  )
)
TableHead.displayName = 'TableHead'

const TableCell = React.forwardRef<HTMLTableCellElement, React.TdHTMLAttributes<HTMLTableCellElement>>(
  ({ className, ...props }, ref) => <td ref={ref} className={cn('py-2.5 pr-4 align-middle', className)} {...props} />
)
TableCell.displayName = 'TableCell'

export { Table, TableHeader, TableBody, TableRow, TableHead, TableCell }
