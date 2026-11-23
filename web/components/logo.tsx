import * as React from 'react'

/**
 * DSO brand mark: a container (hexagonal cube) holding a keyhole, with a two-arrow rotation
 * ring. The container and keyhole follow the text colour; the rotation arrows are always
 * the brand teal. Source of truth: docs/assets/brand/dso-mark.svg.
 */
export function Logo(props: React.SVGProps<SVGSVGElement>) {
  return (
    <svg viewBox="0 0 512 512" fill="none" xmlns="http://www.w3.org/2000/svg" aria-hidden="true" {...props}>
<path d="M256 52 428 152V372L256 472 84 372V152Z" fill="none" stroke="currentColor" strokeWidth="34" strokeLinejoin="round"/>
<path d="M92 170 160 210M420 170 352 210" fill="none" stroke="currentColor" strokeWidth="34" strokeLinecap="round"/>
<path d="M256 244c-22 0-40 17-40 39 0 14 7 26 18 33l-9 40h62l-9-40c11-7 18-19 18-33 0-22-18-39-40-39Z" fill="currentColor"/>
<g fill="none" stroke="#13B8A6" strokeWidth="24" strokeLinecap="round"><path d="M177 228A100 100 0 0 1 327 219"/><path d="M335 352A100 100 0 0 1 185 361"/></g>
<g fill="#13B8A6" stroke="#13B8A6" strokeWidth="6" strokeLinejoin="round"><path d="M353 252L355 212L314 244Z"/><path d="M159 328L157 368L198 336Z"/></g>
    </svg>
  )
}
