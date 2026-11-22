import * as React from 'react'

/**
 * DSO Brand Mark: A cryptographic secret vault core secured within
 * container bracket geometry, representing Docker orchestration + secrets custody.
 */
export function Logo(props: React.SVGProps<SVGSVGElement>) {
  return (
    <svg viewBox="0 0 32 32" fill="none" xmlns="http://www.w3.org/2000/svg" {...props}>
      {/* Container brackets */}
      <path
        d="M8 5H5.5A2.5 2.5 0 0 0 3 7.5v17A2.5 2.5 0 0 0 5.5 27H8"
        stroke="currentColor"
        strokeWidth="2"
        strokeLinecap="round"
        strokeLinejoin="round"
      />
      <path
        d="M24 5h2.5A2.5 2.5 0 0 1 29 7.5v17A2.5 2.5 0 0 1 26.5 27H24"
        stroke="currentColor"
        strokeWidth="2"
        strokeLinecap="round"
        strokeLinejoin="round"
      />
      {/* Central cryptographic lock vault */}
      <rect
        x="9.5"
        y="13"
        width="13"
        height="10.5"
        rx="2.25"
        stroke="currentColor"
        strokeWidth="2"
      />
      <path
        d="M12 13V9.5a4 4 0 0 1 8 0V13"
        stroke="currentColor"
        strokeWidth="2"
        strokeLinecap="round"
      />
      {/* Core secret key node */}
      <circle cx="16" cy="18" r="1.5" fill="currentColor" />
      <path d="M16 19.5v2" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" />
    </svg>
  )
}
