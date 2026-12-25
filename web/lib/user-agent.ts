/**
 * Best-effort reading of a User-Agent string. The value is whatever the client chose to
 * send, so callers must present it as "reported", never as a verified device identity.
 */
export interface ReportedClient {
  browser: string | null
  os: string | null
}

const BROWSERS: Array<[RegExp, string]> = [
  [/Edg(?:e|A|iOS)?\/(\d+)/, 'Edge'],
  [/OPR\/(\d+)/, 'Opera'],
  [/Firefox\/(\d+)|FxiOS\/(\d+)/, 'Firefox'],
  [/(?:Chrome|CriOS)\/(\d+)/, 'Chrome'],
  [/Version\/(\d+)[\d.]*.*Safari\//, 'Safari'],
]

const OSES: Array<[RegExp, string]> = [
  [/Windows NT 10/, 'Windows 10/11'],
  [/Windows NT/, 'Windows'],
  [/Android/, 'Android'],
  [/iPhone|iPad|iPod/, 'iOS'],
  [/Mac OS X|Macintosh/, 'macOS'],
  [/CrOS/, 'ChromeOS'],
  [/Linux|X11/, 'Linux'],
]

export function parseUserAgent(ua: string | undefined | null): ReportedClient {
  if (!ua) return { browser: null, os: null }
  let browser: string | null = null
  for (const [re, name] of BROWSERS) {
    const m = re.exec(ua)
    if (m) {
      const v = m.slice(1).find(Boolean)
      browser = v ? `${name} ${v}` : name
      break
    }
  }
  if (!browser) {
    const tool = /^(curl|Wget|python-requests|Go-http-client)\/?([\d.]*)/i.exec(ua)
    if (tool) browser = tool[2] ? `${tool[1]} ${tool[2]}` : tool[1]
  }
  const os = OSES.find(([re]) => re.test(ua))?.[1] ?? null
  return { browser, os }
}

/** "Chrome 130 on Linux", "Chrome 130", "Linux", or null when nothing could be read. */
export function describeClient(ua: string | undefined | null): string | null {
  const { browser, os } = parseUserAgent(ua)
  if (browser && os) return `${browser} on ${os}`
  return browser ?? os
}
