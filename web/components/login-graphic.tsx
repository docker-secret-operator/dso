import * as React from 'react'

/**
 * Login illustration: how DSO moves a secret. A configured source feeds the DSO agent
 * (the container mark), which delivers to target workloads; the ring around the agent is
 * rotation. Purely decorative (aria-hidden); colours come from the login theme variables.
 */
function Cube({ x, y, s = 1, stroke }: { x: number; y: number; s?: number; stroke: string }) {
  return (
    <g transform={`translate(${x} ${y}) scale(${s})`}>
      <path d="M0 -26 22 -13V13L0 26 -22 13V-13Z" fill="var(--lg-card)" stroke={stroke} strokeWidth="3" strokeLinejoin="round" />
      <path d="M-22 -13 0 0 22 -13" fill="none" stroke={stroke} strokeWidth="3" strokeLinejoin="round" />
    </g>
  )
}

export function LoginGraphic({ className }: { className?: string }) {
  const ink = 'var(--lg-ink)'
  const teal = 'var(--lg-teal)'
  const accent = 'var(--lg-accent)'
  return (
    <svg viewBox="0 0 640 280" className={className} aria-hidden="true" focusable="false">
      {/* flow lines */}
      <g fill="none" strokeWidth="2.5" strokeLinecap="round">
        <path className="lg-flow" d="M118 140H226" stroke={accent} />
        <path className="lg-flow" d="M414 140C450 140 462 70 510 70" stroke={teal} />
        <path className="lg-flow" d="M414 140H510" stroke={teal} />
        <path className="lg-flow" d="M414 140C450 140 462 210 510 210" stroke={teal} />
      </g>

      {/* source: vault / store */}
      <g transform="translate(70 140)">
        <rect x="-44" y="-44" width="88" height="88" rx="16" fill="var(--lg-card)" stroke="var(--lg-border)" strokeWidth="2" />
        <ellipse cx="0" cy="-16" rx="20" ry="8" fill="none" stroke={ink} strokeWidth="3" />
        <path d="M-20 -16V16C-20 21 -11 25 0 25S20 21 20 16V-16M-20 0C-20 5 -11 9 0 9S20 5 20 0" fill="none" stroke={ink} strokeWidth="3" />
        <text y="64" textAnchor="middle" fontSize="13" fontWeight="600" fill="var(--lg-muted)" fontFamily="var(--font-mono), monospace">SOURCE</text>
      </g>

      {/* centre: DSO agent = container + keyhole + rotation ring */}
      <g transform="translate(320 140)">
        <circle r="92" fill="var(--lg-accent-soft)" />
        <circle r="84" fill="none" stroke="var(--lg-border)" strokeWidth="1.5" strokeDasharray="2 6" />
        <g transform="translate(-72 -72) scale(.28)">
          <path d="M256 52 428 152V372L256 472 84 372V152Z" fill="var(--lg-card)" stroke={ink} strokeWidth="30" strokeLinejoin="round" />
          <path d="M92 170 160 210M420 170 352 210" fill="none" stroke={ink} strokeWidth="30" strokeLinecap="round" />
          <path d="M256 244c-22 0-40 17-40 39 0 14 7 26 18 33l-9 40h62l-9-40c11-7 18-19 18-33 0-22-18-39-40-39Z" fill={ink} />
          <g fill="none" stroke={teal} strokeWidth="24" strokeLinecap="round">
            <path d="M158 235A100 100 0 0 1 338 235" />
            <path d="M354 345A100 100 0 0 1 174 345" />
          </g>
          <g fill={teal} stroke={teal} strokeWidth="6" strokeLinejoin="round">
            <path d="M338 235 366 262 326 270Z" />
            <path d="M174 345 146 318 186 310Z" />
          </g>
        </g>
        <text y="118" textAnchor="middle" fontSize="13" fontWeight="700" fill="var(--lg-text)" fontFamily="var(--font-mono), monospace">DSO AGENT</text>
      </g>

      {/* workloads */}
      <Cube x={548} y={70} stroke={ink} />
      <Cube x={548} y={140} stroke={ink} />
      <Cube x={548} y={210} stroke={ink} />
      <text x="548" y="262" textAnchor="middle" fontSize="13" fontWeight="600" fill="var(--lg-muted)" fontFamily="var(--font-mono), monospace">WORKLOADS</text>
    </svg>
  )
}
